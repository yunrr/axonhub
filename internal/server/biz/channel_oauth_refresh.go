// 职责: 协调旧式和命名 OAuth 的条件刷新写回及私有回调快照。
// 关联文件:
//
//	internal/server/biz/channel_llm.go
//	internal/server/biz/channel_internal.go
//	internal/server/biz/channel_oauth_provider.go
//
// 遵循的 Rules:
//
//	.agents/rules/go-general.md
//	.agents/rules/biz-services.md
//
// 注意事项:
//
//	时间戳可能碰撞，最终写回同时比较原始凭证 JSON 与渠道类型。
//	ProjectID 或布局变化必须退出旧 provider，不能将新账户 token 配给旧项目。
package biz

import (
	"context"
	stdsql "database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/oauth"
)

func copyOAuthRefreshCredentials(creds *oauth.OAuthCredentials) *oauth.OAuthCredentials {
	if creds == nil {
		return nil
	}
	copy := *creds
	copy.Scopes = slices.Clone(creds.Scopes)
	return &copy
}

func oauthRefreshSnapshot(ch *ent.Channel) ent.Channel {
	copy := *ch
	copy.Endpoints = slices.Clone(ch.Endpoints)
	for i := range copy.Endpoints {
		if timeout := ch.Endpoints[i].HandshakeTimeoutMs; timeout != nil {
			value := *timeout
			copy.Endpoints[i].HandshakeTimeoutMs = &value
		}
	}
	copy.Credentials.APIKeys = slices.Clone(ch.Credentials.APIKeys)
	copy.Credentials.VertexAPIKeys = slices.Clone(ch.Credentials.VertexAPIKeys)
	copy.Credentials.VertexServiceAccounts = slices.Clone(ch.Credentials.VertexServiceAccounts)
	copy.Credentials.OAuth = copyOAuthRefreshCredentials(ch.Credentials.OAuth)
	copy.Credentials.OAuths = slices.Clone(ch.Credentials.OAuths)
	for i := range copy.Credentials.OAuths {
		copy.Credentials.OAuths[i].Credentials = copyOAuthRefreshCredentials(ch.Credentials.OAuths[i].Credentials)
	}
	if ch.Credentials.Azure != nil {
		azure := *ch.Credentials.Azure
		copy.Credentials.Azure = &azure
	}
	if ch.Credentials.GCP != nil {
		gcp := *ch.Credentials.GCP
		copy.Credentials.GCP = &gcp
	}
	return copy
}

func (svc *ChannelService) oauthRefreshCallback(ch *ent.Channel, ref string) func(context.Context, *oauth.OAuthCredentials) error {
	snapshot := oauthRefreshSnapshot(ch)
	var mu sync.Mutex
	var revision uint64
	retired := false
	return func(ctx context.Context, refreshed *oauth.OAuthCredentials) error {
		mu.Lock()
		defer mu.Unlock()
		if retired {
			return &oauth.CredentialConflictError{}
		}
		next := oauthRefreshSnapshot(&snapshot)
		_, err := authz.RunAsHost(ctx, svc.entFromContext(ctx), "channel-refresh-credentials", func(hostCtx context.Context) (struct{}, error) {
			return struct{}{}, svc.refreshOAuthCredentialWithClient(hostCtx, svc.entFromContext(ctx), &next, ref, refreshed)
		})
		var conflict *oauth.CredentialConflictError
		if err != nil && !errors.As(err, &conflict) {
			return err
		}
		// A caller-owned transaction must not publish rolled-back credentials to
		// the next callback. Concurrent callbacks also cannot rewind its snapshot.
		publish := func() {
			if err == nil {
				svc.advanceCredentialFeedbackRefresh(ch, &snapshot, &next, ref)
			}
			snapshot = next
			retired = conflict != nil && conflict.Credentials == nil
			revision++
		}
		if tx := ent.TxFromContext(ctx); tx != nil {
			expectedRevision := revision
			tx.OnCommit(func(commit ent.Committer) ent.Committer {
				return ent.CommitFunc(func(commitCtx context.Context, tx *ent.Tx) error {
					if err := commit.Commit(commitCtx, tx); err != nil {
						return err
					}
					mu.Lock()
					defer mu.Unlock()
					if revision == expectedRevision {
						publish()
					}
					return nil
				})
			})
		} else {
			publish()
		}
		return err
	}
}

func (svc *ChannelService) refreshOAuthToken(ctx context.Context, ch *ent.Channel, refreshed *oauth.OAuthCredentials) error {
	return svc.refreshOAuthTokenWithClient(ctx, svc.entFromContext(ctx), ch, refreshed)
}

func (svc *ChannelService) refreshOAuthTokenWithClient(ctx context.Context, db *ent.Client, ch *ent.Channel, refreshed *oauth.OAuthCredentials) error {
	return svc.refreshOAuthCredentialWithClient(ctx, db, ch, objects.OAuthCredentialRef, refreshed)
}

func (svc *ChannelService) refreshOAuthCredentialEntry(ctx context.Context, ch *ent.Channel, ref string, refreshed *oauth.OAuthCredentials) error {
	return svc.refreshOAuthCredentialWithClient(ctx, svc.entFromContext(ctx), ch, ref, refreshed)
}

// oauthRefreshEntry deliberately does not resolve a deleted named entry through
// the legacy sentinel. A provider belongs to exactly one credential layout.
func oauthRefreshEntry(ch *ent.Channel, ref string) *objects.NamedOAuthCredentials {
	if len(ch.Credentials.OAuths) > 0 {
		for i := range ch.Credentials.OAuths {
			if ch.Credentials.OAuths[i].ID == ref {
				return &ch.Credentials.OAuths[i]
			}
		}
		return nil
	}
	if ref != objects.OAuthCredentialRef {
		return nil
	}
	entries := ch.Credentials.GetAllOAuthCredentials()
	if ch.Type == channel.TypeAntigravity {
		entries = antigravityCredentialEntries(ch)
	}
	if len(entries) != 1 {
		return nil
	}
	return &entries[0]
}

// oauthRefreshRowPredicate compares the raw value read from the database, rather
// than re-encoding a struct (which could reorder JSON or omit legacy fields).
func oauthRefreshRowPredicate(raw string) func(*sql.Selector) {
	return channelJSONRowPredicate(channel.FieldCredentials, stdsql.NullString{String: raw, Valid: true})
}

func channelJSONRowPredicate(field string, raw stdsql.NullString) func(*sql.Selector) {
	return func(s *sql.Selector) {
		if !raw.Valid {
			s.Where(sql.IsNull(s.C(field)))
			return
		}
		s.Where(sql.P(func(b *sql.Builder) {
			// Ent binds JSON as []byte, which SQLite stores as BLOB. Compare
			// its unchanged UTF-8 bytes as text so legacy TEXT rows also match.
			if b.Dialect() == dialect.SQLite {
				b.WriteString("CAST(").Ident(s.C(field)).WriteString(" AS TEXT)")
			} else {
				b.Ident(s.C(field))
			}
			b.WriteOp(sql.OpEQ)
			switch b.Dialect() {
			case dialect.MySQL:
				b.WriteString("CAST(").Arg(raw.String).WriteString(" AS JSON)")
			case dialect.Postgres:
				b.Arg(raw.String).WriteString("::jsonb")
			default:
				b.Arg(raw.String)
			}
		}))
	}
}

func (svc *ChannelService) refreshOAuthCredentialWithClient(ctx context.Context, db *ent.Client, snapshot *ent.Channel, ref string, refreshed *oauth.OAuthCredentials) error {
	if refreshed == nil {
		return nil
	}
	expected := oauthRefreshSnapshot(snapshot)
	target := oauthRefreshEntry(&expected, ref)
	if target == nil || target.Credentials == nil {
		return &oauth.CredentialConflictError{}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rows []credentialFeedbackRow
		err := db.Channel.Query().Where(channel.IDEQ(snapshot.ID)).
			Select(credentialFeedbackColumns...).Scan(ctx, &rows)
		if err != nil {
			return fmt.Errorf("failed to read channel for OAuth refresh: %w", err)
		}
		if len(rows) == 0 {
			return &oauth.CredentialConflictError{}
		}
		row := rows[0]
		current, err := row.entity(snapshot.ID)
		if err != nil {
			return fmt.Errorf("failed to decode channel for OAuth refresh: %w", err)
		}
		entry := oauthRefreshEntry(current, ref)
		sameBinding := sameCredentialEndpointBinding(current, &expected) &&
			(len(current.Credentials.OAuths) > 0) == (len(expected.Credentials.OAuths) > 0) &&
			entry != nil && entry.Credentials != nil && entry.ProjectID == target.ProjectID
		sameIdentity := sameBinding && oauthCredentialsEqual(entry.Credentials, target.Credentials)
		if len(expected.Credentials.OAuths) == 0 {
			sameIdentity = sameIdentity && current.Credentials.APIKey == expected.Credentials.APIKey &&
				slices.Equal(current.Credentials.APIKeys, expected.Credentials.APIKeys)
		}
		if !sameIdentity {
			snapshot.Credentials = current.Credentials
			snapshot.UpdatedAt = current.UpdatedAt
			var winner *oauth.OAuthCredentials
			if sameBinding {
				winner = copyOAuthRefreshCredentials(entry.Credentials)
			}
			return &oauth.CredentialConflictError{Credentials: winner}
		}

		updated := oauthRefreshSnapshot(current).Credentials
		if len(updated.OAuths) > 0 {
			for i := range updated.OAuths {
				if updated.OAuths[i].ID == ref {
					updated.OAuths[i].Credentials = copyOAuthRefreshCredentials(refreshed)
					break
				}
			}
		} else {
			if current.Type == channel.TypeAntigravity {
				updated.APIKey = refreshed.RefreshToken + "|" + entry.ProjectID
			} else {
				encoded, err := refreshed.ToJSON()
				if err != nil {
					return fmt.Errorf("failed to serialize refreshed credentials: %w", err)
				}
				updated.APIKey = encoded
			}
			updated.OAuth = copyOAuthRefreshCredentials(refreshed)
		}
		saved, err := db.Channel.UpdateOneID(snapshot.ID).
			Where(row.predicates()...).
			SetCredentials(updated).Save(ctx)
		if ent.IsNotFound(err) {
			// Metadata and other entries may merge; the target identity is checked
			// again on every retry, including a final write racing provider Stop.
			continue
		}
		if err != nil {
			return err
		}
		snapshot.Credentials = oauthRefreshSnapshot(saved).Credentials
		snapshot.UpdatedAt = saved.UpdatedAt
		return nil
	}
}

func channelCredentialsEqual(a, b objects.ChannelCredentials) bool {
	return a.APIKey == b.APIKey &&
		oauthCredentialsEqual(a.OAuth, b.OAuth) &&
		slices.EqualFunc(a.OAuths, b.OAuths, func(a, b objects.NamedOAuthCredentials) bool {
			return a.ID == b.ID && a.Name == b.Name && a.ProjectID == b.ProjectID && oauthCredentialsEqual(a.Credentials, b.Credentials)
		}) &&
		slices.Equal(a.APIKeys, b.APIKeys) &&
		a.ManagementAPIKey == b.ManagementAPIKey &&
		azureCredentialsEqual(a.Azure, b.Azure) && gcpCredentialsEqual(a.GCP, b.GCP)
}

func oauthCredentialsEqual(a, b *objects.OAuthCredentials) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ClientID == b.ClientID && a.AccessToken == b.AccessToken &&
		a.RefreshToken == b.RefreshToken && a.IDToken == b.IDToken &&
		a.ExpiresAt.Equal(b.ExpiresAt) && a.TokenType == b.TokenType && slices.Equal(a.Scopes, b.Scopes)
}

func azureCredentialsEqual(a, b *objects.AzureCredential) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.APIVersion == b.APIVersion
}

func gcpCredentialsEqual(a, b *objects.GCPCredential) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Region == b.Region && a.ProjectID == b.ProjectID && a.JSONData == b.JSONData
}

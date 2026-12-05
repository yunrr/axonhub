// 职责: 在快照反馈及自动规则持久化边界核对凭证身份，保留正常刷新提交后的身份连续性。
// 关联文件:
//
//	internal/server/biz/channel_oauth_refresh.go
//	internal/server/biz/channel_auto_disable.go
//	internal/server/biz/channel_apikey.go
//	internal/server/biz/channel_credential_selection.go
//	internal/server/biz/channel.go
//
// 注意事项:
//
//	计数锁只保护进程内发布与修改，不得跨数据库操作或同步缓存重载持有。
//	自动动作使用原身份条件写回；手动禁用不受该私有保护路径影响。
package biz

import (
	"context"
	stdsql "database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/predicate"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
)

var errStaleCredentialFeedback = errors.New("credential feedback no longer belongs to the stored channel")

// Raw JSON is retained for CAS, including legacy TEXT versus JSON/BLOB storage.
type credentialFeedbackRow struct {
	Type            channel.Type      `json:"type"`
	UpdatedAt       time.Time         `json:"updated_at"`
	Credentials     string            `json:"credentials"`
	BaseURL         stdsql.NullString `json:"base_url"`
	Endpoints       stdsql.NullString `json:"endpoints"`
	DisabledAPIKeys stdsql.NullString `json:"disabled_api_keys"`
	Status          channel.Status    `json:"status"`
}

var credentialFeedbackColumns = []string{
	channel.FieldType, channel.FieldUpdatedAt, channel.FieldCredentials,
	channel.FieldBaseURL, channel.FieldEndpoints, channel.FieldDisabledAPIKeys, channel.FieldStatus,
}

func (row credentialFeedbackRow) entity(id int) (*ent.Channel, error) {
	ch := &ent.Channel{ID: id, Type: row.Type, UpdatedAt: row.UpdatedAt, BaseURL: row.BaseURL.String, Status: row.Status}
	if err := json.Unmarshal([]byte(row.Credentials), &ch.Credentials); err != nil {
		return nil, err
	}
	if row.Endpoints.Valid {
		if err := json.Unmarshal([]byte(row.Endpoints.String), &ch.Endpoints); err != nil {
			return nil, err
		}
	}
	if row.DisabledAPIKeys.Valid {
		if err := json.Unmarshal([]byte(row.DisabledAPIKeys.String), &ch.DisabledAPIKeys); err != nil {
			return nil, err
		}
	}
	return ch, nil
}

func (row credentialFeedbackRow) predicates() []predicate.Channel {
	base := channel.BaseURLIsNil()
	if row.BaseURL.Valid {
		base = channel.BaseURLEQ(row.BaseURL.String)
	}
	return []predicate.Channel{
		channel.TypeEQ(row.Type), channel.UpdatedAtEQ(row.UpdatedAt), channel.StatusEQ(row.Status), base,
		oauthRefreshRowPredicate(row.Credentials), channelJSONRowPredicate(channel.FieldEndpoints, row.Endpoints),
		channelJSONRowPredicate(channel.FieldDisabledAPIKeys, row.DisabledAPIKeys),
	}
}

func sameCredentialEndpointBinding(a, b *ent.Channel) bool {
	if a.Type != b.Type || strings.TrimRight(a.BaseURL, "/") != strings.TrimRight(b.BaseURL, "/") {
		return false
	}
	// Use the ordinary runtime resolver, including defaults and legacy HTTP/WS intent.
	resolve := func(c *ent.Channel) map[string]objects.ChannelEndpoint {
		endpoints := (&Channel{Channel: c}).resolveOrdinaryEndpoints()
		byFormat := make(map[string]objects.ChannelEndpoint, len(endpoints))
		for _, ep := range endpoints {
			if ep.BaseURL == "" {
				ep.BaseURL = c.BaseURL
			}
			ep.BaseURL = strings.TrimRight(ep.BaseURL, "/")
			ep.Transport = endpointTransport(ep)
			ep.HandshakeTimeoutMs = nil // timeout is not an authentication destination
			byFormat[ep.APIFormat] = ep
		}
		return byFormat
	}
	left, right := resolve(a), resolve(b)
	if len(left) != len(right) {
		return false
	}
	for key, ep := range left {
		if other, ok := right[key]; !ok || ep != other {
			return false
		}
	}
	return true
}

func sameFeedbackCredential(a, b *ent.Channel, ref string) bool {
	if !sameCredentialEndpointBinding(a, b) {
		return false
	}
	if a.Credentials.IsOAuth() || b.Credentials.IsOAuth() {
		if (len(a.Credentials.OAuths) > 0) != (len(b.Credentials.OAuths) > 0) {
			return false
		}
		left, right := oauthRefreshEntry(a, ref), oauthRefreshEntry(b, ref)
		return left != nil && right != nil && left.ProjectID == right.ProjectID && oauthCredentialsEqual(left.Credentials, right.Credentials)
	}
	if ref == "" {
		return channelCredentialsEqual(a.Credentials, b.Credentials)
	}
	if !slices.Contains(a.Credentials.GetAllCredentialRefs(), ref) || !slices.Contains(b.Credentials.GetAllCredentialRefs(), ref) {
		return false
	}
	// Non-OAuth credentials can carry project/region/service-account bindings.
	return channelCredentialsEqual(a.Credentials, b.Credentials) &&
		slices.Equal(a.Credentials.VertexAPIKeys, b.Credentials.VertexAPIKeys) &&
		slices.Equal(a.Credentials.VertexServiceAccounts, b.Credentials.VertexServiceAccounts)
}

// Caller holds apiKeyErrorCountsLock; publication and every counter mutation use it.
func (svc *ChannelService) credentialFeedbackCurrentLocked(perf *PerformanceRecord) bool {
	if !svc.currentCredentialFeedback(perf) {
		return false
	}
	published := svc.credentialFeedbackSnapshots[perf.ChannelID]
	return published == nil || published == perf.CredentialSnapshot
}

func (svc *ChannelService) publishCredentialFeedbackSnapshot(ch *Channel) {
	svc.apiKeyErrorCountsLock.Lock()
	defer svc.apiKeyErrorCountsLock.Unlock()
	svc.publishCredentialFeedbackSnapshotLocked(ch)
}

func (svc *ChannelService) publishCredentialFeedbackSnapshotLocked(ch *Channel) {
	if svc.credentialFeedbackSnapshots == nil {
		svc.credentialFeedbackSnapshots = make(map[int]*Channel)
	}
	previous := svc.credentialFeedbackSnapshots[ch.ID]
	if previous == ch {
		return
	}
	if ch.feedbackCredentials == nil {
		copy := oauthRefreshSnapshot(ch.Channel)
		ch.feedbackCredentials = &copy
	}
	if previous != nil {
		expected := previous.feedbackCredentials
		if expected == nil {
			expected = previous.Channel
		}
		same := sameCredentialEndpointBinding(expected, ch.Channel) && slices.Equal(expected.Credentials.GetAllCredentialRefs(), ch.Credentials.GetAllCredentialRefs())
		for _, ref := range expected.Credentials.GetAllCredentialRefs() {
			same = same && sameFeedbackCredential(expected, ch.Channel, ref)
		}
		if !same {
			delete(svc.apiKeyErrorCounts, ch.ID)
		}
		// Claims belong to a concrete snapshot, even when the row identity is unchanged.
		delete(svc.apiKeyRuleActionsInFlight, ch.ID)
	}
	svc.credentialFeedbackSnapshots[ch.ID] = ch
}

func (svc *ChannelService) credentialFeedbackExpected(perf *PerformanceRecord) (*ent.Channel, error) {
	svc.apiKeyErrorCountsLock.Lock()
	defer svc.apiKeyErrorCountsLock.Unlock()
	ch := perf.CredentialSnapshot
	if ch == nil || ch.ID != perf.ChannelID || ch.apiKeyOverride != "" {
		return nil, errStaleCredentialFeedback
	}
	expected := ch.feedbackCredentials
	if expected == nil {
		expected = ch.Channel
	}
	copy := oauthRefreshSnapshot(expected)
	return &copy, nil
}

func (svc *ChannelService) readCredentialFeedbackRow(ctx context.Context, perf *PerformanceRecord) (*credentialFeedbackRow, error) {
	expected, err := svc.credentialFeedbackExpected(perf)
	if err != nil {
		return nil, err
	}
	row, err := authz.RunAsHost(ctx, svc.entFromContext(ctx), "channel-credential-feedback", func(hostCtx context.Context) (*credentialFeedbackRow, error) {
		var rows []credentialFeedbackRow
		if err := svc.entFromContext(ctx).Channel.Query().Where(channel.IDEQ(perf.ChannelID)).Select(credentialFeedbackColumns...).Scan(hostCtx, &rows); err != nil {
			return nil, fmt.Errorf("failed to read credential feedback identity: %w", err)
		}
		if len(rows) != 1 {
			return nil, errStaleCredentialFeedback
		}
		stored, err := rows[0].entity(perf.ChannelID)
		if err != nil {
			return nil, err
		}
		if !sameFeedbackCredential(expected, stored, perf.APIKey) {
			return nil, errStaleCredentialFeedback
		}
		return &rows[0], nil
	})
	if err != nil && !errors.Is(err, errStaleCredentialFeedback) {
		log.Warn(ctx, "Failed to validate credential feedback", log.Int("channel_id", perf.ChannelID), log.Cause(err))
	}
	return row, err
}

// Match the entity used to compute a mutation against the raw CAS read as well.
func (svc *ChannelService) credentialFeedbackMutationPredicates(ctx context.Context, perf *PerformanceRecord, ch *ent.Channel) ([]predicate.Channel, error) {
	if perf == nil {
		return nil, nil
	} // explicit manual/plugin API
	row, err := svc.readCredentialFeedbackRow(ctx, perf)
	if err != nil {
		return nil, err
	}
	current, err := row.entity(ch.ID)
	if err != nil {
		return nil, err
	}
	if !sameFeedbackCredential(ch, current, perf.APIKey) || !ch.UpdatedAt.Equal(current.UpdatedAt) || ch.Status != current.Status || !slices.EqualFunc(ch.DisabledAPIKeys, current.DisabledAPIKeys, func(a, b objects.DisabledAPIKey) bool {
		return a.Key == b.Key && a.DisabledAt.Equal(b.DisabledAt) && a.ErrorCode == b.ErrorCode && a.Reason == b.Reason && a.QuotaDisabled == b.QuotaDisabled &&
			((a.ExpiresAt == nil && b.ExpiresAt == nil) || (a.ExpiresAt != nil && b.ExpiresAt != nil && a.ExpiresAt.Equal(*b.ExpiresAt)))
	}) {
		return nil, errStaleCredentialFeedback
	}
	return row.predicates(), nil
}

// Only a successful guarded service refresh may advance this snapshot's identity.
// This changes feedback bookkeeping, never the serving entity or provider tokens.
func (svc *ChannelService) advanceCredentialFeedbackRefresh(source, before, after *ent.Channel, ref string) {
	svc.apiKeyErrorCountsLock.Lock()
	defer svc.apiKeyErrorCountsLock.Unlock()
	current := svc.GetEnabledChannel(source.ID)
	if current == nil || current.Channel != source {
		return
	}
	expected := current.feedbackCredentials
	if expected == nil {
		expected = current.Channel
	}
	if !sameFeedbackCredential(expected, before, ref) {
		return
	}
	next := oauthRefreshSnapshot(expected)
	if len(next.Credentials.OAuths) > 0 {
		for i := range next.Credentials.OAuths {
			if next.Credentials.OAuths[i].ID == ref {
				next.Credentials.OAuths[i].Credentials = copyOAuthRefreshCredentials(oauthRefreshEntry(after, ref).Credentials)
			}
		}
	} else {
		next.Credentials = oauthRefreshSnapshot(after).Credentials
	}
	current.feedbackCredentials = &next
}

// Check raw mutation outcome without turning stale feedback into retryable failure.
func staleCredentialMutation(err error, perf *PerformanceRecord) error {
	if perf != nil && ent.IsNotFound(err) {
		return errStaleCredentialFeedback
	}
	return err
}

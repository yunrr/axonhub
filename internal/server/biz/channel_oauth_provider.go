package biz

import (
	"context"
	"fmt"
	"strings"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/oauth"
	"github.com/looplj/axonhub/llm/transformer/openai/copilot"
)

// oauthCredentialEntry couples one named OAuth credential entry with its
// per-entry token getter and optional auto refresher.
type oauthCredentialEntry struct {
	ref       string
	name      string
	projectID string
	getter    oauth.TokenGetter
	refresher AutoRefresher
}

// EntryTokenProviderBuilder builds the token getter (and optional auto
// refresher) for a single named OAuth credential entry. The returned refresher
// may be nil when the provider manages no background refresh.
type EntryTokenProviderBuilder func(entry *objects.NamedOAuthCredentials) (getter oauth.TokenGetter, refresher AutoRefresher, err error)

// RotatingOAuthTokenProvider selects one of the channel's OAuth credential
// entries per request using the existing API key policy and shared state.
// The selected entry ref is stored in the request context so that
// performance recording, auto-disable and scheduled recovery attribute failures
// to the exact credential that served the request.
type RotatingOAuthTokenProvider struct {
	channel  *Channel
	entries  []*oauthCredentialEntry
	byRef    map[string]*oauthCredentialEntry
	selector auth.APIKeyProvider
}

// newRotatingOAuthTokenProvider builds one token provider per OAuth credential
// entry. When the channel carries an API key override that matches an entry
// ref (channel key test flow), only that entry is built.
func newRotatingOAuthTokenProvider(
	ch *Channel,
	entries []objects.NamedOAuthCredentials,
	channelName string,
	build EntryTokenProviderBuilder,
) (*RotatingOAuthTokenProvider, error) {
	if len(entries) == 0 {
		return nil, fmt.Errorf("channel %s has no oauth credentials", channelName)
	}

	selector := newMultiKeyProvider(ch)
	// Only the explicit credential-test path may bypass disable records.
	if ch.apiKeyOverride != "" {
		found := false
		for i := range entries {
			if entries[i].ID == ch.apiKeyOverride {
				entries = []objects.NamedOAuthCredentials{entries[i]}
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("specified oauth credential is not configured for channel %s", channelName)
		}
		selector = auth.NewStaticKeyProvider(ch.apiKeyOverride)
	} else if len(selectableKeys(ch)) == 0 {
		return nil, fmt.Errorf("no enabled oauth credential configured for channel %s", channelName)
	}

	provider := &RotatingOAuthTokenProvider{
		channel:  ch,
		byRef:    make(map[string]*oauthCredentialEntry, len(entries)),
		selector: selector,
	}

	for i := range entries {
		entry := entries[i]
		if entry.ID == "" || provider.byRef[entry.ID] != nil {
			return nil, fmt.Errorf("invalid oauth credential identity for channel %s", channelName)
		}
		entry.Credentials = copyOAuthRefreshCredentials(entry.Credentials)
		if entry.Credentials == nil {
			return nil, fmt.Errorf("oauth credential of channel %s has no credentials", channelName)
		}

		getter, refresher, err := build(&entry)
		if err != nil {
			return nil, fmt.Errorf("failed to build oauth token provider for channel %s: %w", channelName, err)
		}

		e := &oauthCredentialEntry{
			ref:       entry.ID,
			name:      entry.Name,
			projectID: entry.ProjectID,
			getter:    getter,
			refresher: refresher,
		}

		provider.entries = append(provider.entries, e)
		provider.byRef[e.ref] = e
	}

	return provider, nil
}

// projectIDFor returns the provider-side project bound to a credential entry.
func (p *RotatingOAuthTokenProvider) projectIDFor(ref string) string {
	if entry := p.byRef[ref]; entry != nil {
		return entry.projectID
	}

	return ""
}

// selectEntry picks the credential entry for this request and records its ref
// in the request context, so failure bookkeeping can attribute the request to
// the exact credential.
func (p *RotatingOAuthTokenProvider) selectEntry(ctx context.Context) (*oauthCredentialEntry, error) {
	ref := p.selector.Get(ctx)
	entry := p.byRef[ref]
	if entry == nil {
		return nil, fmt.Errorf("no enabled oauth credential available for channel %s", p.channel.Name)
	}

	contexts.WithChannelAPIKey(ctx, ref)

	return entry, nil
}

// Get implements oauth.TokenGetter.
func (p *RotatingOAuthTokenProvider) Get(ctx context.Context) (*oauth.OAuthCredentials, error) {
	entry, err := p.selectEntry(ctx)
	if err != nil {
		return nil, err
	}

	return entry.getter.Get(ctx)
}

// GetToken implements the copilot-style token provider interface so the
// rotating provider can be passed to transformers that expect GetToken.
func (p *RotatingOAuthTokenProvider) GetToken(ctx context.Context) (string, error) {
	entry, err := p.selectEntry(ctx)
	if err != nil {
		return "", err
	}

	creds, err := entry.getter.Get(ctx)
	if err != nil {
		return "", err
	}

	return creds.AccessToken, nil
}

// GetForRequest implements antigravity.RequestCredentialSource: it returns the
// selected credential together with the Google Cloud project bound to it.
func (p *RotatingOAuthTokenProvider) GetForRequest(ctx context.Context) (*oauth.OAuthCredentials, string, error) {
	entry, err := p.selectEntry(ctx)
	if err != nil {
		return nil, "", err
	}

	creds, err := entry.getter.Get(ctx)
	if err != nil {
		return nil, "", err
	}

	return creds, p.projectIDFor(entry.ref), nil
}

// StartAutoRefresh starts the background refresh of every per-entry provider.
func (p *RotatingOAuthTokenProvider) StartAutoRefresh(ctx context.Context, opts oauth.AutoRefreshOptions) {
	for _, entry := range p.entries {
		if entry.refresher != nil {
			entry.refresher.StartAutoRefresh(ctx, opts)
		}
	}
}

// StopAutoRefresh stops the background refresh of every per-entry provider.
func (p *RotatingOAuthTokenProvider) StopAutoRefresh() {
	for _, entry := range p.entries {
		if entry.refresher != nil {
			entry.refresher.StopAutoRefresh()
		}
	}
}

// assembleOAuthTokenProvider builds the token provider for an OAuth channel:
// a rotating provider that selects one named credential entry per request.
// It also serves single-entry channels (including the legacy single OAuth
// layout), whose rotating wrapper always writes the selected credential ref
// into the request context for per-credential disable bookkeeping.
func (svc *ChannelService) assembleOAuthTokenProvider(
	c *ent.Channel,
	ch *Channel,
	buildEntry func(entry *objects.NamedOAuthCredentials, onRefreshed func(ctx context.Context, refreshed *oauth.OAuthCredentials) error) (oauth.TokenGetter, AutoRefresher, error),
) (*RotatingOAuthTokenProvider, error) {
	return newRotatingOAuthTokenProvider(ch, c.Credentials.GetAllOAuthCredentials(), c.Name,
		func(entry *objects.NamedOAuthCredentials) (oauth.TokenGetter, AutoRefresher, error) {
			return buildEntry(entry, svc.onOAuthEntryRefreshed(c, entry.ID))
		})
}

// antigravityCredentialEntries normalizes an antigravity channel's credentials
// into named entries. Entry-based channels are taken as-is; legacy channels
// keep the "refreshToken|projectID" composite in APIKey and are parsed into a
// single sentinel entry. Reuse persisted OAuth only when it belongs to that
// refresh token, so changing accounts cannot reuse the previous access token.
func antigravityCredentialEntries(c *ent.Channel) []objects.NamedOAuthCredentials {
	if len(c.Credentials.OAuths) > 0 {
		return c.Credentials.OAuths
	}

	refreshToken, projectID := parseAntigravityCreds(strings.TrimSpace(c.Credentials.APIKey))
	creds := &oauth.OAuthCredentials{RefreshToken: refreshToken}
	if saved := c.Credentials.OAuth; saved != nil &&
		(refreshToken == "" || saved.RefreshToken == "" || saved.RefreshToken == refreshToken) {
		*creds = *saved
		if creds.RefreshToken == "" {
			creds.RefreshToken = refreshToken
		}
	}
	if creds.RefreshToken == "" && creds.AccessToken == "" {
		return nil
	}

	return []objects.NamedOAuthCredentials{{
		ID:          objects.OAuthCredentialRef,
		ProjectID:   projectID,
		Credentials: creds,
	}}
}

// parseAntigravityCreds splits the legacy "refreshToken|projectID" composite.
func parseAntigravityCreds(apiKey string) (string, string) {
	parts := strings.Split(apiKey, "|")
	if len(parts) >= 2 {
		return parts[0], parts[1]
	}

	return apiKey, ""
}

// copilotTokenGetterAdapter adapts the Copilot token exchanger to the generic
// oauth.TokenGetter interface consumed by the rotating provider.
type copilotTokenGetterAdapter struct {
	provider *copilot.CopilotTokenProvider
}

func (a copilotTokenGetterAdapter) Get(ctx context.Context) (*oauth.OAuthCredentials, error) {
	token, err := a.provider.GetToken(ctx)
	if err != nil {
		return nil, err
	}

	return &oauth.OAuthCredentials{AccessToken: token}, nil
}

package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/oauth"
	"github.com/looplj/axonhub/llm/transformer/antigravity"
)

// fetchAntigravityModels queries the account catalog rather than a static model list.
// Like Codex discovery, it reuses saved credentials, proxy settings and token persistence.
func (f *ModelFetcher) fetchAntigravityModels(ctx context.Context, input FetchModelsInput) ([]ModelIdentify, error) {
	proxy := input.Proxy
	var trustedChannel *ent.Channel
	usesStoredMaterial := false
	raw := ""
	if input.APIKey != nil {
		raw = strings.TrimSpace(*input.APIKey)
	}
	if input.ChannelID != nil {
		ch, err := f.channelService.entFromContext(ctx).Channel.Get(ctx, *input.ChannelID)
		if err != nil {
			return nil, fmt.Errorf("failed to get Antigravity channel: %w", err)
		}
		if proxy == nil && ch.Settings != nil {
			proxy = ch.Settings.Proxy
		}
		if fetchModelsInputMatchesChannel(input, ch) {
			trustedChannel = ch
		}
		if raw == "" {
			if trustedChannel == nil {
				return nil, fmt.Errorf("credentials are required when channel type or base URL is changed")
			}
			raw = trustedChannel.Credentials.APIKey
			usesStoredMaterial = raw != ""
		}
	}

	var credentials *oauth.OAuthCredentials
	persistRefresh := false
	projectID := ""
	if strings.HasPrefix(strings.TrimSpace(raw), "{") {
		parsed, err := oauth.ParseCredentialsJSON(raw)
		if err != nil {
			return nil, fmt.Errorf("failed to parse Antigravity OAuth credentials: %w", err)
		}
		credentials = parsed
		var project struct {
			ProjectID string `json:"project_id"`
		}
		if err := json.Unmarshal([]byte(raw), &project); err != nil {
			return nil, fmt.Errorf("failed to parse Antigravity project: %w", err)
		}
		projectID = project.ProjectID
	} else {
		refreshToken, project, _ := strings.Cut(strings.TrimSpace(raw), "|")
		projectID = project
		if trustedChannel != nil && raw == trustedChannel.Credentials.APIKey {
			saved := trustedChannel.Credentials.OAuth
			// Create/update/restore may retain OAuth data from a different account.
			// Without a legacy APIKey, saved OAuth is the channel's sole identity.
			if saved == nil || (saved.AccessToken == "" && saved.RefreshToken == "") ||
				(refreshToken != "" && saved.RefreshToken == refreshToken) || trustedChannel.Credentials.APIKey == "" {
				credentials = saved
				usesStoredMaterial = usesStoredMaterial || saved != nil
				// Only a matching legacy refreshToken|projectID can write back.
				persistRefresh = projectID != ""
			}
		}
		if credentials == nil {
			credentials = &oauth.OAuthCredentials{RefreshToken: refreshToken}
		}
	}
	credentialsCopy := *credentials
	if credentialsCopy.RefreshToken == "" && !strings.HasPrefix(raw, "{") {
		credentialsCopy.RefreshToken = strings.SplitN(raw, "|", 2)[0]
	}
	if credentialsCopy.AccessToken == "" && credentialsCopy.RefreshToken == "" {
		return nil, fmt.Errorf("Antigravity OAuth credentials are required to fetch models")
	}
	if input.Proxy != nil && (usesStoredMaterial || persistRefresh) {
		if err := authz.RequireSystemUserScope(ctx, scopes.ScopeWriteChannels); err != nil {
			return nil, err
		}
	}
	var onRefreshed func(context.Context, *oauth.OAuthCredentials) error
	if persistRefresh {
		onRefreshed = f.channelService.onTokenRefreshed(trustedChannel)
	}
	httpClient := f.httpClient
	if proxy != nil {
		httpClient = httpClient.WithProxy(proxy)
	}
	if credentialsCopy.ClientID == "" {
		credentialsCopy.ClientID = antigravity.ClientID
	}
	if len(credentialsCopy.Scopes) == 0 {
		credentialsCopy.Scopes = antigravity.Scopes
	}
	tokens := antigravity.NewTokenProvider(oauth.TokenProviderParams{
		Credentials: &credentialsCopy,
		HTTPClient:  httpClient,
		OnRefreshed: onRefreshed,
	})
	refreshed, err := tokens.Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve Antigravity OAuth token: %w", err)
	}
	body := map[string]string{}
	if projectID != "" {
		body["project"] = projectID
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("failed to encode Antigravity model request: %w", err)
	}
	headers := http.Header{"Content-Type": []string{"application/json"}, "Accept": []string{"application/json"}}
	antigravity.SetClientHeaders(headers)
	headers.Set("Authorization", "Bearer "+refreshed.AccessToken)
	response, err := httpClient.Do(ctx, &httpclient.Request{
		Method:  http.MethodPost,
		URL:     antigravity.EndpointProd + "/v1internal:fetchAvailableModels",
		Headers: headers,
		Body:    encoded,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to fetch Antigravity model catalog: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch Antigravity model catalog: status %d", response.StatusCode)
	}
	var catalog struct {
		Models map[string]struct {
			IsInternal bool `json:"isInternal"`
		} `json:"models"`
	}
	if err := json.Unmarshal(response.Body, &catalog); err != nil {
		return nil, fmt.Errorf("failed to parse Antigravity model catalog: %w", err)
	}
	models := make([]ModelIdentify, 0, len(catalog.Models))
	for id, model := range catalog.Models {
		if strings.TrimSpace(id) != "" && !model.IsInternal {
			models = append(models, ModelIdentify{ID: id})
		}
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	if len(models) == 0 {
		return nil, fmt.Errorf("Antigravity model catalog contains no available public models")
	}
	return models, nil
}

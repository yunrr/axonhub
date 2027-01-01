package biz

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/oauth"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
	"github.com/looplj/axonhub/llm/transformer/anthropic/claudecode"
	"github.com/looplj/axonhub/llm/transformer/antigravity"
	"github.com/looplj/axonhub/llm/transformer/bailian"
	"github.com/looplj/axonhub/llm/transformer/cerebras"
	"github.com/looplj/axonhub/llm/transformer/cline"
	"github.com/looplj/axonhub/llm/transformer/cloudflare"
	"github.com/looplj/axonhub/llm/transformer/deepseek"
	"github.com/looplj/axonhub/llm/transformer/doubao"
	"github.com/looplj/axonhub/llm/transformer/fireworks"
	"github.com/looplj/axonhub/llm/transformer/gemini"
	geminioai "github.com/looplj/axonhub/llm/transformer/gemini/openai"
	"github.com/looplj/axonhub/llm/transformer/interactions"
	"github.com/looplj/axonhub/llm/transformer/jina"
	"github.com/looplj/axonhub/llm/transformer/longcat"
	"github.com/looplj/axonhub/llm/transformer/minimax"
	"github.com/looplj/axonhub/llm/transformer/mistral"
	mistralvibe "github.com/looplj/axonhub/llm/transformer/mistral/vibe"
	"github.com/looplj/axonhub/llm/transformer/modelscope"
	"github.com/looplj/axonhub/llm/transformer/moonshot"
	"github.com/looplj/axonhub/llm/transformer/nanogpt"
	"github.com/looplj/axonhub/llm/transformer/ollama"
	"github.com/looplj/axonhub/llm/transformer/openai"
	"github.com/looplj/axonhub/llm/transformer/openai/codex"
	"github.com/looplj/axonhub/llm/transformer/openai/copilot"
	"github.com/looplj/axonhub/llm/transformer/openai/decisions"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/opencode"
	"github.com/looplj/axonhub/llm/transformer/openrouter"
	"github.com/looplj/axonhub/llm/transformer/typesafe"
	"github.com/looplj/axonhub/llm/transformer/xai"
	xaisubscription "github.com/looplj/axonhub/llm/transformer/xai/subscription"
	"github.com/looplj/axonhub/llm/transformer/zai"
	zenmuxtransformer "github.com/looplj/axonhub/llm/transformer/zenmux"
)

const (
	zenmuxOpenAIBaseURL    = "https://zenmux.ai/api/v1"
	zenmuxAnthropicBaseURL = "https://zenmux.ai/api/anthropic"
	zenmuxGeminiBaseURL    = "https://zenmux.ai/api/vertex-ai"
)

type AutoRefresher interface {
	StartAutoRefresh(ctx context.Context, opts oauth.AutoRefreshOptions)
	StopAutoRefresh()
}

// sourcePriority defines the tie-breaking order when two model entries
// collide after lowercasing — higher number wins.
var sourcePriority = map[string]int{"direct": 4, "auto_trim": 3, "mapping": 2, "prefix": 1}

func (svc *ChannelService) setupAutoRefresh(ch *Channel, refresher AutoRefresher, opts oauth.AutoRefreshOptions) {
	opts.OnRefreshRejected = func(code string) {
		svc.publishOAuthRefreshRejected(context.Background(), ch.Channel, code)
	}
	ch.startTokenProvider = func() {
		refresher.StartAutoRefresh(context.Background(), opts)
	}
	ch.stopTokenProvider = refresher.StopAutoRefresh
}

func (c *Channel) IsModelSupported(model string) bool {
	entries := c.GetModelEntries()
	_, ok := entries[model]

	return ok
}

// CustomizeExecutor implements pipeline.ChannelCustomizedExecutor interface
// This allows the channel to provide a custom HTTP client with proxy support.
func (c *Channel) CustomizeExecutor(executor pipeline.Executor) pipeline.Executor {
	if c.HTTPClient != nil {
		// Return the HTTP client as the executor for this channel
		return c.HTTPClient
	}
	// Fall back to the default executor if no custom HTTP client is configured
	return executor
}

func (c *Channel) ChooseModel(model string) (string, error) {
	entries := c.GetModelEntries()

	entry, ok := entries[model]
	if !ok {
		return "", fmt.Errorf("model %s not supported in channel %s", model, c.Name)
	}

	return entry.ActualModel, nil
}

// getProxyConfig extracts proxy configuration from channel settings
// Returns nil if no proxy configuration is set (backward compatibility).
func getProxyConfig(channelSettings *objects.ChannelSettings) *httpclient.ProxyConfig {
	if channelSettings == nil || channelSettings.Proxy == nil {
		// Backward compatibility: default to environment proxy type
		return &httpclient.ProxyConfig{
			Type: httpclient.ProxyTypeEnvironment,
		}
	}

	return channelSettings.Proxy
}

// getHttpClient returns the injected default HTTP client when no custom proxy is configured,
// or creates a new one with proxy support (inheriting TLS settings from the default client).
func (svc *ChannelService) getHttpClient(channelSettings *objects.ChannelSettings) *httpclient.HttpClient {
	if channelSettings == nil || channelSettings.Proxy == nil {
		return svc.httpClient
	}

	return svc.httpClient.WithProxy(channelSettings.Proxy)
}

// buildChannel creates a Channel with precomputed caches (transformer is set separately).
func buildChannel(c *ent.Channel, httpClient *httpclient.HttpClient) *Channel {
	// Precompute disabled key set for O(1) lookup
	disabledKeySet := make(map[string]struct{}, len(c.DisabledAPIKeys))
	for _, dk := range c.DisabledAPIKeys {
		if dk.Key != "" && !dk.IsExpired() {
			disabledKeySet[dk.Key] = struct{}{}
		}
	}

	ch := &Channel{
		Channel:                     c,
		HTTPClient:                  httpClient,
		cachedDisabledKeySet:        disabledKeySet,
		cachedEnabledAPIKeys:        c.Credentials.GetEnabledAPIKeys(c.DisabledAPIKeys),
		cachedEnabledCredentialRefs: c.Credentials.GetEnabledCredentialRefs(c.DisabledAPIKeys),
	}
	ch.cachedCredentialRefs = allCredentialRefs(ch)
	ch.cachedEnabledCredentialRefs = enabledCredentialRefs(ch)
	if c.Type == channel.TypeGeminiVertex {
		ch.cachedEnabledAPIKeys = ch.cachedEnabledCredentialRefs
	}

	// Precompute other caches
	entries := ch.GetModelEntries()
	headers := ch.GetHeaderOverrideOperations()
	params := ch.GetBodyOverrideOperations()

	if log.DebugEnabled(context.Background()) {
		log.Debug(context.Background(), "pre cached settings",
			log.String("channel", ch.Name),
			log.Int("entries", len(entries)),
			log.Int("headers", len(headers)),
			log.Int("params", len(params)),
		)
	}

	return ch
}

// isKeylessChannel reports whether a channel deliberately configures no
// credential at all, i.e. it points at an upstream that needs no
// authentication (a local gateway, an open relay).
//
// It must not be confused with a channel that authenticates another way: an
// OAuth-only Codex, Claude Code or Copilot channel also has no selectable API
// key, but sending that request without Authorization would silently drop the
// account's credentials. That includes partially written OAuth objects, which
// IsOAuth rejects because it only accepts a usable access token. Callers
// therefore treat only a completely empty credential set as keyless and fail
// closed for everything else.
func isKeylessChannel(ch *Channel) bool {
	if ch.apiKeyOverride != "" {
		return false
	}

	return !ch.Credentials.HasAnyCredential()
}

// isEmptyGCPCredential reports whether a GCP credential carries no data at all.
// The membership judgment lives on ChannelCredentials so request construction
// and model discovery cannot drift apart.
func isEmptyGCPCredential(credential *objects.GCPCredential) bool {
	return objects.IsEmptyGCPCredential(credential)
}

// getAPIKeyProvider returns an APIKeyProvider based on the channel.
// If multiple enabled API keys are configured, it returns a TraceStickyKeyProvider for consistent hashing.
// Otherwise, it returns a StaticKeyProvider.
//
// A channel with no selectable key returns an error. Callers that legitimately
// authenticate without an API key must not call this function. Ollama leaves
// the provider nil in that case, and a nil provider tells the transformer to
// send the request with no credentials. The Codex and Claude Code outbounds go
// through getOAuthTokenProvider instead, which tolerates a channel that
// configures no credential at all.
func getAPIKeyProvider(ch *Channel) (auth.APIKeyProvider, error) {
	// OAuth refs are internal identities and must never become API-key auth.
	if ch.Credentials.IsOAuth() || ch.Type == channel.TypeAntigravity {
		return nil, fmt.Errorf("api key authentication is not available for channel %s", ch.Name)
	}
	if ch.apiKeyOverride != "" {
		return NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider(ch.apiKeyOverride)), nil
	}

	enabled := ch.cachedEnabledAPIKeys
	if len(enabled) == 0 {
		// A channel that configures no credential at all targets an unauthenticated
		// upstream: an empty static provider makes the transformer omit the
		// Authorization header instead of failing the request. An OAuth-only
		// channel reaches here too and must keep failing closed, because dropping
		// its Authorization header would silently strip the account credentials.
		if isKeylessChannel(ch) {
			return NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider("")), nil
		}

		return nil, fmt.Errorf("no enabled api key configured for channel %s", ch.Name)
	}

	// Keep the configured policy active whenever the channel holds more than one
	// key, even if only one is selectable right now. Falling back to a static
	// provider drops the fixed cursor and the success counter, so traffic snaps
	// back to a re-enabled key and round_robin_success loses the successes
	// reported while the channel was down to one key.
	if len(enabled) > 1 || len(ch.Credentials.GetAllCredentialRefs()) > 1 {
		return NewChannelAPIKeyContextProvider(newMultiKeyProvider(ch)), nil
	}

	if len(enabled) == 1 {
		return NewChannelAPIKeyContextProvider(auth.NewStaticKeyProvider(enabled[0])), nil
	}

	return nil, fmt.Errorf("no enabled api key configured for channel %s", ch.Name)
}

// getOAuthTokenProvider adapts the channel API key into the token getter the
// Codex and Claude Code outbounds expect. A channel with no configured key at
// all has nothing to adapt, so it yields empty credentials and the shared HTTP
// auth layer omits the Authorization header instead of failing the request.
func getOAuthTokenProvider(ch *Channel) (oauth.TokenGetter, error) {
	if isKeylessChannel(ch) {
		return oauth.NewStaticTokenProvider(&oauth.OAuthCredentials{}), nil
	}

	apiKeyProvider, err := getAPIKeyProvider(ch)
	if err != nil {
		return nil, err
	}

	return oauth.NewAPIKeyTokenProvider(apiKeyProvider.Get), nil
}

// BuildOutboundByAPIFormat returns the outbound transformer for a resolved endpoint API format.
// If the channel does not support the format, returns an error.
func BuildOutboundByAPIFormat(ch *Channel, apiFormat string) (transformer.Outbound, error) {
	if ch.Outbounds == nil {
		return nil, fmt.Errorf("channel %s has no outbounds configured", ch.Name)
	}

	out, ok := ch.Outbounds[apiFormat]
	if !ok {
		return nil, fmt.Errorf("channel %s does not support api_format %q", ch.Name, apiFormat)
	}

	return out, nil
}

func isOpencodeChannelType(channelType channel.Type) bool {
	return channelType == channel.TypeOpencode || channelType == channel.TypeOpencodeResponses || channelType == channel.TypeOpencodeAnthropic
}

func usesOpencodeSessionHeader(channelType channel.Type) bool {
	return channelType == channel.TypeOpencodeGo || channelType == channel.TypeOpencodeGoAnthropic || isOpencodeChannelType(channelType)
}

// buildChannelWithOutbounds builds a Channel with its outbound transformers
// populated from the channel's resolved default endpoints.
//
// A channel always has one primary default endpoint, which is the first item in
// the resolved default endpoint list and backs Channel.Outbound for backward
// compatibility. Additional default endpoints are peer capability surfaces for
// the same channel type, each bound to exactly one API format.
func (svc *ChannelService) buildChannelWithOutbounds(c *ent.Channel, apiKeyOverride ...string) (*Channel, error) {
	ch, err := svc.buildChannelWithTransformer(c, apiKeyOverride...)
	if err != nil {
		return nil, err
	}

	defaultEndpoints := ch.DefaultEndpoints()
	rawUserEndpoints := c.Endpoints
	userEndpoints := NormalizeEndpoints(c.Endpoints, c.BaseURL)

	if len(defaultEndpoints) == 0 && len(userEndpoints) == 0 {
		return ch, nil
	}

	outbounds := make(map[string]transformer.Outbound)
	type outboundAlias struct {
		format string
		out    transformer.Outbound
	}
	var aliases []outboundAlias

	for _, ep := range defaultEndpoints {
		if ep.APIFormat == "" {
			continue
		}

		if ((c.Type != channel.TypeXai && c.Type != channel.TypeOpencode) || ep.APIFormat == ch.Outbound.APIFormat().String()) &&
			(c.Type != channel.TypeMistralStudio || !isResponsesEndpoint(ep.APIFormat)) &&
			(c.Type != channel.TypeCodex || !isNativeImageFormat(ep.APIFormat)) &&
			(c.Type != channel.TypeCodex || !isResponsesEndpoint(ep.APIFormat) || ep.APIFormat == ch.Outbound.APIFormat().String()) {
			outbounds[ep.APIFormat] = ch.Outbound
			continue
		}

		out, err := svc.buildNonDefaultEndpointOutbound(c, ch, ep)
		if err != nil {
			return nil, fmt.Errorf("failed to build default outbound for api_format %q on channel %s: %w", ep.APIFormat, c.Name, err)
		}
		if isOpencodeChannelType(c.Type) {
			out = opencode.WithSessionHeader(out)
		}
		outbounds[ep.APIFormat] = out
	}

	for i, ep := range userEndpoints {
		// Realtime owns a bidirectional session and must never instantiate an HTTP transformer.
		if ep.APIFormat == llm.APIFormatQwenRealtimeWebSocket.String() || ep.APIFormat == llm.APIFormatOpenAIRealtimeWebSocket.String() {
			continue
		}
		if ep.APIFormat == "" {
			continue
		}
		out, err := svc.buildNonDefaultEndpointOutbound(c, ch, ep)
		if err != nil {
			return nil, fmt.Errorf("failed to build outbound for api_format %q on channel %s: %w", ep.APIFormat, c.Name, err)
		}
		if usesOpencodeSessionHeader(c.Type) {
			out = opencode.WithSessionHeader(out)
		}
		outbounds[ep.APIFormat] = out
		if rawFormat := rawUserEndpoints[i].APIFormat; rawFormat != "" && rawFormat != ep.APIFormat {
			aliases = append(aliases, outboundAlias{format: rawFormat, out: out})
		}
	}
	for _, alias := range aliases {
		if _, exists := outbounds[alias.format]; !exists {
			outbounds[alias.format] = alias.out
		}
	}

	if len(outbounds) == 0 {
		return ch, nil
	}

	ch.Outbounds = outbounds

	return ch, nil
}

func endpointTransport(ep objects.ChannelEndpoint) string {
	if ep.APIFormat == llm.APIFormatOpenAIResponseWebSocket.String() {
		return objects.ChannelEndpointTransportWebSocket
	}
	if ep.Transport != "" {
		return ep.Transport
	}

	baseURL := strings.TrimSpace(strings.ToLower(ep.BaseURL))
	if strings.HasPrefix(baseURL, "ws://") || strings.HasPrefix(baseURL, "wss://") {
		return objects.ChannelEndpointTransportWebSocket
	}

	return ""
}

func primaryEndpointTransport(c *ent.Channel, apiFormat string) string {
	if c == nil {
		return ""
	}

	for _, ep := range c.Endpoints {
		if ep.APIFormat != apiFormat {
			continue
		}

		if ep.BaseURL == "" {
			ep.BaseURL = c.BaseURL
		}

		return endpointTransport(ep)
	}
	if apiFormat == llm.APIFormatOpenAIResponse.String() {
		for _, ep := range c.Endpoints {
			if ep.APIFormat == llm.APIFormatOpenAIResponseWebSocket.String() {
				return objects.ChannelEndpointTransportWebSocket
			}
		}
	}

	return endpointTransport(objects.ChannelEndpoint{BaseURL: c.BaseURL})
}

func (svc *ChannelService) buildCodexOutbound(
	c *ent.Channel,
	ch *Channel,
	baseURL string,
	transport string,
	alphaSearchPath string,
	httpClient *httpclient.HttpClient,
	endpointPath ...string,
) (transformer.Outbound, error) {
	return svc.buildCodexOutboundWithRefresh(c, ch, baseURL, transport, alphaSearchPath, httpClient, svc.onTokenRefreshed(c), endpointPath...)
}

func (svc *ChannelService) buildCodexOutboundWithRefresh(
	c *ent.Channel,
	ch *Channel,
	baseURL string,
	transport string,
	alphaSearchPath string,
	httpClient *httpclient.HttpClient,
	onRefreshed func(context.Context, *oauth.OAuthCredentials) error,
	endpointPath ...string,
) (transformer.Outbound, error) {
	path := ""
	if len(endpointPath) > 0 {
		path = endpointPath[0]
	}
	ops := channelHeaderOverrideOperations(c)
	clientVersion := func() string { return svc.resolveCodexClientVersion(ops).Version }
	if c.Credentials.IsOAuth() {
		if ch != nil {
			if existing, ok := ch.Outbound.(*codex.OutboundTransformer); ok {
				if tokens := existing.TokenProvider(); tokens != nil {
					return codex.NewOutboundTransformer(codex.Params{
						TokenProvider:   tokens,
						BaseURL:         baseURL,
						Transport:       transport,
						AlphaSearchPath: alphaSearchPath,
						EndpointPath:    path,
						ClientVersion:   clientVersion,
					})
				}
			}
		}

		// Detached callers (the Codex model catalog) have no Channel to rotate
		// credentials over and need a plain provider they can rebind to another
		// HTTP client, so build one directly from the channel credentials.
		if ch == nil {
			credsJSON := strings.TrimSpace(c.Credentials.APIKey)
			if c.Credentials.OAuth != nil {
				o := c.Credentials.OAuth

				creds, err := (&oauth.OAuthCredentials{
					AccessToken:  o.AccessToken,
					RefreshToken: o.RefreshToken,
					ClientID:     o.ClientID,
					ExpiresAt:    o.ExpiresAt,
					TokenType:    o.TokenType,
					Scopes:       o.Scopes,
				}).ToJSON()
				if err != nil {
					return nil, fmt.Errorf("failed to encode codex oauth credentials: %w", err)
				}

				credsJSON = creds
			}

			creds, err := oauth.ParseCredentialsJSON(credsJSON)
			if err != nil {
				return nil, fmt.Errorf("failed to parse codex oauth credentials: %w", err)
			}

			return codex.NewOutboundTransformer(codex.Params{
				TokenProvider: codex.NewTokenProvider(codex.TokenProviderParams{
					Credentials: creds,
					HTTPClient:  httpClient,
					OnRefreshed: onRefreshed,
				}),
				BaseURL:         baseURL,
				Transport:       transport,
				AlphaSearchPath: alphaSearchPath,
				EndpointPath:    path,
			})
		}

		tokens, err := svc.assembleOAuthTokenProvider(c, ch,
			func(entry *objects.NamedOAuthCredentials, onRefreshed func(ctx context.Context, refreshed *oauth.OAuthCredentials) error) (oauth.TokenGetter, AutoRefresher, error) {
				p := codex.NewTokenProvider(codex.TokenProviderParams{
					Credentials: entry.Credentials,
					HTTPClient:  httpClient,
					OnRefreshed: onRefreshed,
				})

				return p, p, nil
			})
		if err != nil {
			return nil, fmt.Errorf("failed to build codex oauth token providers: %w", err)
		}

		if ch.startTokenProvider == nil {
			svc.setupAutoRefresh(ch, tokens, oauth.AutoRefreshOptions{})
		}

		return codex.NewOutboundTransformer(codex.Params{
			TokenProvider:   tokens,
			BaseURL:         baseURL,
			Transport:       transport,
			AlphaSearchPath: alphaSearchPath,
			EndpointPath:    path,
			ClientVersion:   clientVersion,
		})
	}

	tokens, err := getOAuthTokenProvider(ch)
	if err != nil {
		return nil, err
	}

	return codex.NewOutboundTransformer(codex.Params{
		TokenProvider:   tokens,
		BaseURL:         baseURL,
		Transport:       transport,
		AlphaSearchPath: alphaSearchPath,
		EndpointPath:    path,
		ClientVersion:   clientVersion,
	})
}

// buildNonDefaultEndpointOutbound creates a transformer for a user-configured
// endpoint override. Default endpoints are handled by buildChannelWithOutbounds
// and always use the primary outbound.
// Multiple api_format values may share the same provider outbound implementation.
func (svc *ChannelService) buildNonDefaultEndpointOutbound(
	c *ent.Channel,
	ch *Channel,
	ep objects.ChannelEndpoint,
) (transformer.Outbound, error) {
	if c.Type == channel.TypeGeminiVertex && len(c.Credentials.VertexServiceAccounts) > 0 &&
		ep.APIFormat != llm.APIFormatGeminiContents.String() && ep.APIFormat != llm.APIFormatGeminiEmbedding.String() && ep.APIFormat != llm.APIFormatGeminiInteractions.String() {
		return nil, errors.New("Vertex service accounts require Gemini endpoints")
	}
	// Codex and image endpoints authenticate with the channel's own token
	// provider. Only the generic transformers below ask for an API key, and
	// they must fail closed when the channel does not have one.
	withAPIKey := func(build func(auth.APIKeyProvider) (transformer.Outbound, error)) (transformer.Outbound, error) {
		provider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, fmt.Errorf("%w for api_format %q", err, ep.APIFormat)
		}

		return build(provider)
	}

	baseURL := c.BaseURL
	if ep.BaseURL != "" {
		baseURL = ep.BaseURL
	} else {
		ep.BaseURL = baseURL
	}
	if isCommandCodeChannelType(c.Type) {
		if err := validateCommandCodeBaseURL(baseURL); err != nil {
			return nil, err
		}
	}
	if isNativeImageFormat(ep.APIFormat) && c.Type == channel.TypeCodex && ep.Transport != objects.ChannelEndpointTransportWebSocket {
		primary, ok := ch.Outbound.(*codex.OutboundTransformer)
		if !ok {
			return nil, fmt.Errorf("channel %s requires a Codex outbound for Images", c.Name)
		}
		return codex.NewImageOutboundTransformer(codex.ImageParams{TokenProvider: primary.TokenProvider(), BaseURL: baseURL, EndpointPath: ep.Path})
	}
	if endpointTransport(ep) == objects.ChannelEndpointTransportWebSocket && !supportsWebSocketTransport(ep.APIFormat) {
		return nil, fmt.Errorf("websocket transport only supports api_format %q", llm.APIFormatOpenAIResponse.String())
	}
	switch ep.APIFormat {
	case llm.APIFormatOpenAIChatCompletion.String():
		if c.Type == channel.TypeCline {
			return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
				return cline.NewOutboundTransformerWithConfig(&cline.Config{
					BaseURL:        baseURL,
					EndpointPath:   ep.Path,
					APIKeyProvider: provider,
				})
			})
		}
		if c.Type == channel.TypeMistralStudio {
			return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
				return mistral.NewOutboundTransformerWithConfig(&mistral.Config{
					BaseURL:        baseURL,
					EndpointPath:   ep.Path,
					APIKeyProvider: provider,
				})
			})
		}
		if c.Type == channel.TypeMistralVibe {
			return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
				return mistralvibe.NewOutboundTransformerWithConfig(&mistralvibe.Config{
					BaseURL:        baseURL,
					EndpointPath:   ep.Path,
					APIKeyProvider: provider,
				})
			})
		}

		// Empty paths on existing custom endpoints historically used the generic
		// OpenAI transformer, which appends /v1. There is no persisted flag that
		// distinguishes those records from newer family endpoints, so only opt into
		// a family transformer when the base URL explicitly carries its provider
		// version. An explicit path is unambiguous and always uses the family
		// transformer. This preserves old /v1 routes while retaining family-specific
		// request handling for new /v4 and /v3 endpoints.
		if ep.Path != "" || providerChatEndpointUsesFamilyVersion(c.Type, baseURL) {
			if outbound, ok, err := newProviderChatOutbound(c.Type, ch, baseURL, ep.Path); ok {
				return outbound, err
			}
		}

		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return openai.NewOutboundTransformerWithConfig(&openai.Config{
				PlatformType:   openai.PlatformOpenAI,
				BaseURL:        baseURL,
				APIKeyProvider: provider,
				EndpointPath:   ep.Path,
			})
		})
	case llm.APIFormatOpenAICompletion.String():
		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return openai.NewCompletionOutboundTransformer(&openai.Config{
				BaseURL:        baseURL,
				APIKeyProvider: provider,
				EndpointPath:   ep.Path,
			})
		})
	case llm.APIFormatOpenAIResponse.String(),
		llm.APIFormatOpenAIResponseWebSocket.String(),
		llm.APIFormatOpenAIResponseCompact.String():
		transport := endpointTransport(ep)
		if (c.Type == channel.TypeCodex || c.Type == channel.TypeFenno) &&
			(ep.APIFormat == llm.APIFormatOpenAIResponse.String() || ep.APIFormat == llm.APIFormatOpenAIResponseWebSocket.String()) {
			return svc.buildCodexOutbound(c, ch, baseURL, transport, "", ch.HTTPClient, ep.Path)
		}
		if c.Type == channel.TypeMistralStudio && ep.APIFormat == llm.APIFormatOpenAIResponse.String() {
			return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
				return mistral.NewResponsesOutboundTransformerWithConfig(&responses.Config{
					BaseURL:        baseURL,
					APIKeyProvider: provider,
					EndpointPath:   ep.Path,
					Transport:      transport,
				})
			})
		}
		if c.Type == channel.TypeMistralVibe && ep.APIFormat == llm.APIFormatOpenAIResponse.String() {
			return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
				return mistralvibe.NewResponsesOutboundTransformerWithConfig(&responses.Config{
					BaseURL:        baseURL,
					APIKeyProvider: provider,
					EndpointPath:   ep.Path,
					Transport:      transport,
				})
			})
		}

		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return responses.NewOutboundTransformerWithConfig(&responses.Config{
				BaseURL:        baseURL,
				APIKeyProvider: provider,
				EndpointPath:   ep.Path,
				Transport:      transport,
			})
		})
	case llm.APIFormatOpenAIAlphaSearch.String():
		if c.Type == channel.TypeCodex {
			return svc.buildCodexOutbound(c, ch, baseURL, endpointTransport(ep), ep.Path, ch.HTTPClient)
		}

		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return openai.NewOutboundTransformerWithConfig(&openai.Config{
				PlatformType:   openai.PlatformOpenAI,
				BaseURL:        baseURL,
				APIKeyProvider: provider,
				EndpointPath:   ep.Path,
			})
		})
	case llm.APIFormatOpenAIDecisions.String():
		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return decisions.NewOutboundTransformerWithConfig(&decisions.Config{
				BaseURL:        baseURL,
				APIKeyProvider: provider,
				EndpointPath:   ep.Path,
			})
		})
	case llm.APIFormatOpenAIEmbedding.String(),
		llm.APIFormatOpenAIModeration.String(),
		llm.APIFormatOpenAIImageGeneration.String(),
		llm.APIFormatOpenAIImageEdit.String(),
		llm.APIFormatOpenAIImageVariation.String(),
		llm.APIFormatOpenAIVideo.String(),
		llm.APIFormatOpenAISpeech.String(),
		llm.APIFormatOpenAITranscription.String(),
		llm.APIFormatOpenAITranslation.String():
		if c.Type == channel.TypeMinimax && ep.APIFormat == llm.APIFormatOpenAIImageGeneration.String() {
			return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
				return minimax.NewOutboundTransformerWithConfig(&minimax.Config{
					BaseURL:        baseURL,
					EndpointPath:   ep.Path,
					APIKeyProvider: provider,
				})
			})
		}
		if c.Type == channel.TypeMistralStudio && isMistralSupportedNonChatFormat(ep.APIFormat) {
			return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
				return mistral.NewOutboundTransformerWithConfig(&mistral.Config{
					BaseURL:        baseURL,
					EndpointPath:   ep.Path,
					APIKeyProvider: provider,
				})
			})
		}
		if c.Type == channel.TypeMistralVibe {
			switch ep.APIFormat {
			case llm.APIFormatOpenAIEmbedding.String(),
				llm.APIFormatOpenAIModeration.String(),
				llm.APIFormatOpenAISpeech.String():
				return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
					return mistralvibe.NewOutboundTransformerWithConfig(&mistralvibe.Config{
						BaseURL:        baseURL,
						EndpointPath:   ep.Path,
						APIKeyProvider: provider,
					})
				})
			case llm.APIFormatOpenAITranscription.String():
				return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
					return mistral.NewOutboundTransformerWithConfig(&mistral.Config{
						BaseURL:        baseURL,
						EndpointPath:   ep.Path,
						APIKeyProvider: provider,
					})
				})
			}
		}

		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return openai.NewOutboundTransformerWithConfig(&openai.Config{
				PlatformType:   openai.PlatformOpenAI,
				BaseURL:        baseURL,
				APIKeyProvider: provider,
				EndpointPath:   ep.Path,
			})
		})
	case llm.APIFormatZenmuxVideo.String():
		if !isZenmuxChannelType(c.Type) {
			return nil, fmt.Errorf("api_format %q is only supported by ZenMux channel types", ep.APIFormat)
		}

		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return zenmuxtransformer.NewOutboundTransformerWithConfig(&zenmuxtransformer.Config{
				BaseURL:        baseURL,
				EndpointPath:   ep.Path,
				APIKeyProvider: provider,
			})
		})
	case llm.APIFormatAnthropicMessage.String():
		// Command Code requires Authorization: Bearer. OpenCode Console accepts
		// both Bearer and x-api-key for Anthropic Messages, and we use Bearer
		// consistently across both its Anthropic-format channel types and channels
		// opting into a custom Anthropic endpoint. Ordinary Anthropic direct
		// channels keep X-API-Key.
		switch {
		case isCommandCodeChannelType(c.Type):
			return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
				return anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
					Type:           anthropic.PlatformCommandCode,
					BaseURL:        baseURL,
					APIKeyProvider: provider,
					EndpointPath:   ep.Path,
				})
			})
		case isOpencodeChannelType(c.Type):
			return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
				return anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
					Type:           anthropic.PlatformOpenCode,
					BaseURL:        baseURL,
					APIKeyProvider: provider,
					EndpointPath:   ep.Path,
				})
			})
		}

		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
				Type:                         anthropic.PlatformDirect,
				BaseURL:                      baseURL,
				APIKeyProvider:               provider,
				EndpointPath:                 ep.Path,
				OmitImplicitBudgetWithEffort: isBailianChannelType(c.Type),
			})
		})
	case llm.APIFormatGeminiInteractions.String():
		if c.Type == channel.TypeGeminiVertex {
			return newVertexInteractionsOutbound(ch, baseURL, ep.Path)
		}
		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return interactions.NewOutboundTransformerWithConfig(interactions.Config{
				BaseURL: baseURL, APIKeyProvider: provider, EndpointPath: ep.Path,
			})
		})
	case llm.APIFormatGeminiContents.String():
		if c.Type == channel.TypeGeminiVertex {
			return newVertexOutbound(ch, baseURL, ep.Path)
		}
		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return gemini.NewOutboundTransformerWithConfig(gemini.Config{
				BaseURL:        baseURL,
				APIKeyProvider: provider,
				EndpointPath:   ep.Path,
				PlatformType:   ch.platformTypeForGeminiEndpoint(),
			})
		})
	case llm.APIFormatGeminiEmbedding.String():
		if c.Type == channel.TypeGeminiVertex {
			return newVertexOutbound(ch, baseURL, ep.Path)
		}
		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return gemini.NewOutboundTransformerWithConfig(gemini.Config{
				BaseURL:        baseURL,
				APIKeyProvider: provider,
				EndpointPath:   ep.Path,
				PlatformType:   ch.platformTypeForGeminiEndpoint(),
			})
		})
	case llm.APIFormatJinaRerank.String(), llm.APIFormatJinaEmbedding.String():
		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return jina.NewOutboundTransformerWithConfig(&jina.Config{
				BaseURL:        baseURL,
				APIKeyProvider: provider,
				EndpointPath:   ep.Path,
			})
		})
	case llm.APIFormatTypeSafeSystemOne.String():
		if c.Type == channel.TypeCloudflare {
			return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
				return cloudflare.NewSystemOneOutboundTransformerWithConfig(&cloudflare.Config{
					BaseURL:        baseURL,
					APIKeyProvider: provider,
					EndpointPath:   ep.Path,
				})
			})
		}

		return withAPIKey(func(provider auth.APIKeyProvider) (transformer.Outbound, error) {
			return typesafe.NewOutboundTransformerWithConfig(&typesafe.Config{
				BaseURL:        baseURL,
				APIKeyProvider: provider,
				EndpointPath:   ep.Path,
			})
		})
	default:
		return nil, fmt.Errorf("unsupported api_format %q", ep.APIFormat)
	}
}

func newProviderChatOutbound(
	channelType channel.Type,
	ch *Channel,
	baseURL string,
	endpointPath string,
) (transformer.Outbound, bool, error) {
	// Unknown channel types fall through to the generic OpenAI transformer.
	// Resolve the key only after the type matches, so a channel without an API
	// key is not rejected before the generic builder gets a chance to handle it.
	switch channelType {
	case channel.TypeZai, channel.TypeZhipu, channel.TypeZhipuAnthropic, channel.TypeZaiAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, true, err
		}

		outbound, err := zai.NewOutboundTransformerWithConfig(&zai.Config{
			BaseURL:        baseURL,
			Version:        "v4",
			EndpointPath:   endpointPath,
			APIKeyProvider: apiKeyProvider,
		})
		return outbound, true, err
	case channel.TypeXiaomi, channel.TypeXiaomiAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, true, err
		}

		outbound, err := zai.NewOutboundTransformerWithConfig(&zai.Config{
			BaseURL:        baseURL,
			Version:        "v1",
			EndpointPath:   endpointPath,
			APIKeyProvider: apiKeyProvider,
		})
		return outbound, true, err
	case channel.TypeDoubao, channel.TypeVolcengine, channel.TypeDoubaoAnthropic, channel.TypeVolcengineAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, true, err
		}

		outbound, err := doubao.NewOutboundTransformerWithConfig(&doubao.Config{
			BaseURL:        baseURL,
			EndpointPath:   endpointPath,
			APIKeyProvider: apiKeyProvider,
		})
		return outbound, true, err
	default:
		return nil, false, nil
	}
}

func isBailianChannelType(typ channel.Type) bool {
	return typ == channel.TypeBailian || typ == channel.TypeBailianAnthropic || typ == channel.TypeBailianResponses
}

func isMistralSupportedNonChatFormat(apiFormat string) bool {
	switch apiFormat {
	case llm.APIFormatOpenAIEmbedding.String(),
		llm.APIFormatOpenAIModeration.String(),
		llm.APIFormatOpenAISpeech.String(),
		llm.APIFormatOpenAITranscription.String():
		return true
	default:
		return false
	}
}

func providerChatEndpointUsesFamilyVersion(channelType channel.Type, baseURL string) bool {
	if channelType == channel.TypeXiaomi || channelType == channel.TypeXiaomiAnthropic {
		// Xiaomi uses v1, so the family and generic transformers have the same
		// route convention. Keep its provider-specific request handling.
		return true
	}

	version := ""
	switch channelType {
	case channel.TypeZai, channel.TypeZhipu, channel.TypeZhipuAnthropic, channel.TypeZaiAnthropic:
		version = "v4"
	case channel.TypeDoubao, channel.TypeVolcengine, channel.TypeDoubaoAnthropic, channel.TypeVolcengineAnthropic:
		version = "v3"
	default:
		return false
	}

	return urlPathContainsSegment(baseURL, version)
}

func urlPathContainsSegment(rawURL, segment string) bool {
	rawURL = strings.TrimSuffix(rawURL, "##")
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}

	return slices.Contains(strings.Split(strings.Trim(parsed.Path, "/"), "/"), segment)
}

func validateCommandCodeBaseURL(rawURL string) error {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return fmt.Errorf("Command Code base URL must use HTTPS")
	}

	return nil
}

//nolint:maintidx // Checked.
func (svc *ChannelService) buildChannelWithTransformer(c *ent.Channel, apiKeyOverride ...string) (*Channel, error) {
	// Validate credentials required by channel types with provider-specific authentication.
	overrideAPIKey := ""
	if len(apiKeyOverride) > 0 {
		overrideAPIKey = strings.TrimSpace(apiKeyOverride[0])
	}

	//nolint:exhaustive // Checked.
	switch c.Type {
	case channel.TypeGeminiVertex:
		if err := ValidateVertexAPIKeys(c.Type, c.Credentials); err != nil {
			return nil, err
		}
		if overrideAPIKey != "" {
			if !slices.Contains(c.Credentials.GetAllCredentialRefs(), overrideAPIKey) {
				return nil, errors.New("specified Vertex credential is not configured")
			}
		} else if len(c.Credentials.GetEnabledCredentialRefs(c.DisabledAPIKeys)) == 0 {
			return nil, errors.New("no enabled Vertex credential configured")
		}
	case channel.TypeCodex, channel.TypeClaudecode:
		// Both types support OAuth and third-party relays. A relay may run
		// without authentication, so a channel with neither OAuth nor an API
		// key still builds: it is treated as the third-party flavour and the
		// outbound omits the Authorization header.
	case channel.TypeGithubCopilot, channel.TypeXaiSubscription:
		if !c.Credentials.IsOAuth() {
			return nil, fmt.Errorf("missing oauth credentials for channel %s", c.Name)
		}
	case channel.TypeAntigravity:
		// Antigravity keeps either the legacy "refreshToken|projectID" composite
		// in APIKey or named OAuth credential entries in OAuths. Its protocol has
		// no unauthenticated mode, so credentials stay required.
		if strings.TrimSpace(c.Credentials.APIKey) == "" && len(c.Credentials.OAuths) == 0 {
			return nil, fmt.Errorf("missing api key for channel %s", c.Name)
		}
	case channel.TypeAnthropicGcp, channel.TypeAnthropicFake, channel.TypeOpenaiFake:
		// These channel types don't use API keys:
		// - anthropic_gcp uses GCP credentials JSON
		// - *_fake are test-only
	case channel.TypeOllama, channel.TypeOllamaAnthropic:
		// Ollama is often run locally without an API key. An apiKeyOverride
		// (channel key test flow) may also supply a key when none are stored,
		// so skip the stored-key check here.
	case channel.TypeCommandcode, channel.TypeCommandcodeAnthropic:
		// Command Code normally authenticates inference with a Bearer API key
		// (the quota collection cookie is never an inference credential), but a
		// keyless deployment is allowed: the outbound omits the header and lets
		// the upstream decide.
	default:
		// OpenCode Console keeps its upstream enabled-key requirement. The
		// existing relay types may run without authentication.
		if isOpencodeChannelType(c.Type) && len(c.Credentials.GetEnabledAPIKeys(c.DisabledAPIKeys)) == 0 {
			return nil, fmt.Errorf("missing api key for channel %s", c.Name)
		}
	}

	if c.BaseURL == "" {
		switch c.Type { //nolint:exhaustive // Only ZenMux types have defaults applied here.
		case channel.TypeZenmux, channel.TypeZenmuxResponses, channel.TypeZenmuxVideo:
			c.BaseURL = zenmuxOpenAIBaseURL
		case channel.TypeZenmuxAnthropic:
			c.BaseURL = zenmuxAnthropicBaseURL
		case channel.TypeZenmuxGemini:
			c.BaseURL = zenmuxGeminiBaseURL
		default:
		}
	}

	httpClient := svc.getHttpClient(c.Settings)
	if isCommandCodeChannelType(c.Type) {
		if err := validateCommandCodeBaseURL(c.BaseURL); err != nil {
			return nil, err
		}
		httpClient = httpClient.WithRejectHTTPSDowngrade()
	}
	ch := buildChannel(c, httpClient)
	// Attach the shared key-selection state for the strategies that remember the
	// key in use (fixed / round_robin_success). Nil otherwise. The snapshot the
	// state reads from is published separately, by the enabled-channel cache.
	ch.apiKeyState = svc.apiKeySelectionStateFor(ch)

	if overrideAPIKey != "" {
		ch.apiKeyOverride = overrideAPIKey
	}

	switch c.Type {
	case channel.TypeDoubao, channel.TypeVolcengine:
		transformer, _, err := newProviderChatOutbound(c.Type, ch, c.BaseURL, "")
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeFireworks:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := fireworks.NewOutboundTransformerWithConfig(&fireworks.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeCline:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := cline.NewOutboundTransformerWithConfig(&cline.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeMistralStudio:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := mistral.NewOutboundTransformerWithConfig(&mistral.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeMistralVibe:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := mistralvibe.NewOutboundTransformerWithConfig(&mistralvibe.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeOpenrouter:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := openrouter.NewOutboundTransformerWithConfig(&openrouter.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeCerebras:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := cerebras.NewOutboundTransformerWithConfig(&cerebras.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeNanogpt:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := nanogpt.NewOutboundTransformerWithConfig(&nanogpt.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeNanogptResponses, channel.TypeZenmuxResponses:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := responses.NewOutboundTransformerWithConfig(&responses.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeZai, channel.TypeZhipu:
		transformer, _, err := newProviderChatOutbound(c.Type, ch, c.BaseURL, "")
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeXiaomi:
		transformer, _, err := newProviderChatOutbound(c.Type, ch, c.BaseURL, "")
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeDeepseek:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := deepseek.NewOutboundTransformerWithConfig(&deepseek.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeMoonshot:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := moonshot.NewOutboundTransformerWithConfig(&moonshot.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeXai:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := xai.NewOutboundTransformerWithConfig(&xai.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeXaiResponses:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := responses.NewOutboundTransformerWithConfig(&responses.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeXaiSubscription:
		tokens, err := svc.assembleOAuthTokenProvider(c, ch,
			func(entry *objects.NamedOAuthCredentials, onRefreshed func(ctx context.Context, refreshed *oauth.OAuthCredentials) error) (oauth.TokenGetter, AutoRefresher, error) {
				p := xaisubscription.NewTokenProvider(xaisubscription.TokenProviderParams{
					Credentials: entry.Credentials,
					HTTPClient:  httpClient,
					OnRefreshed: onRefreshed,
				})

				return p, p, nil
			})
		if err != nil {
			return nil, fmt.Errorf("failed to build xAI subscription token providers for channel %s: %w", c.Name, err)
		}

		outbound, err := xaisubscription.NewOutboundTransformer(tokens)
		if err != nil {
			return nil, fmt.Errorf("failed to create xAI subscription outbound transformer: %w", err)
		}

		ch.Outbound = outbound
		svc.setupAutoRefresh(ch, tokens, oauth.AutoRefreshOptions{})

		return ch, nil
	case channel.TypeLongcatAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformLongCat,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeAnthropic, channel.TypeQiniuAnthropic, channel.TypeMinimaxAnthropic, channel.TypeZenmuxAnthropic, channel.TypeVolcengineAnthropic, channel.TypeAihubmixAnthropic, channel.TypeXiaomiAnthropic, channel.TypeEvolinkAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformDirect,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeCommandcodeAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformCommandCode,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeClaudecode:
		// Check if using OAuth credentials first
		if c.Credentials.IsOAuth() {
			tokens, err := svc.assembleOAuthTokenProvider(c, ch,
				func(entry *objects.NamedOAuthCredentials, onRefreshed func(ctx context.Context, refreshed *oauth.OAuthCredentials) error) (oauth.TokenGetter, AutoRefresher, error) {
					creds := entry.Credentials
					if creds.RefreshToken == "" && creds.ExpiresAt.IsZero() {
						// Only the upstream can check the validity of an access-only
						// token with no known expiry.
						return oauth.NewStaticTokenProvider(creds), nil, nil
					}

					p := claudecode.NewTokenProvider(oauth.TokenProviderParams{
						Credentials: creds,
						HTTPClient:  httpClient,
						OnRefreshed: onRefreshed,
					})

					return p, p, nil
				})
			if err != nil {
				return nil, fmt.Errorf("failed to build claudecode oauth token providers: %w", err)
			}

			transformer, err := claudecode.NewOutboundTransformer(claudecode.Params{
				TokenProvider:   tokens,
				BaseURL:         c.BaseURL,
				IsOfficial:      true,
				AccountIdentity: strconv.Itoa(c.ID),
			})
			if err != nil {
				return nil, fmt.Errorf("failed to create claudecode outbound transformer: %w", err)
			}

			ch.Outbound = transformer
			svc.setupAutoRefresh(ch, tokens, oauth.AutoRefreshOptions{})

			return ch, nil
		}

		// Non-OAuth: use APIKeyProvider for multi-key rotation support; a
		// keyless channel gets empty credentials and sends no Authorization.
		tokens, err := getOAuthTokenProvider(ch)
		if err != nil {
			return nil, err
		}

		transformer, err := claudecode.NewOutboundTransformer(claudecode.Params{
			TokenProvider:   tokens,
			BaseURL:         c.BaseURL,
			IsOfficial:      false,
			AccountIdentity: strconv.Itoa(c.ID),
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create claudecode outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeDeepseekAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformDeepSeek,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeDoubaoAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformDoubao,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeMoonshotAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformMoonshot,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeZhipuAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformZhipu,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeZaiAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformZai,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil

	case channel.TypeAnthropicAWS:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformBedrock,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeAnthropicGcp:
		// For anthropic_vertex, we need to create a VertexTransformer with GCP credentials
		// The transformer will handle Google Vertex AI integration
		if c.Credentials.GCP == nil {
			return nil, errors.New("GCP credentials are required for anthropic_vertex channel")
		}

		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:      anthropic.PlatformVertex,
			Region:    c.Credentials.GCP.Region,
			ProjectID: c.Credentials.GCP.ProjectID,
			JSONData:  c.Credentials.GCP.JSONData,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeAnthropicFake:
		// For anthropic_fake, we use the fake transformer for testing
		ch.Outbound = anthropic.NewFakeTransformer()
		return ch, nil
	case channel.TypeOpenaiFake:
		ch.Outbound = openai.NewFakeTransformer()
		return ch, nil
	case channel.TypeModelscope:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := modelscope.NewOutboundTransformerWithConfig(&modelscope.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
			HTTPClient:     ch.HTTPClient,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeGeminiOpenai:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := geminioai.NewOutboundTransformerWithConfig(&geminioai.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeLongcat:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := longcat.NewOutboundTransformerWithConfig(&longcat.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeBailian:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := bailian.NewOutboundTransformerWithConfig(&bailian.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeBailianResponses:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := responses.NewOutboundTransformerWithConfig(&responses.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeBailianAnthropic, channel.TypeMoonshotCoding:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:                         anthropic.PlatformDirect,
			BaseURL:                      c.BaseURL,
			APIKeyProvider:               apiKeyProvider,
			OmitImplicitBudgetWithEffort: isBailianChannelType(c.Type),
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeOpencodeGoAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformDirect,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = opencode.WithSessionHeader(transformer)

		return ch, nil
	case channel.TypeOpencodeGo:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := opencode.NewOutboundTransformerWithConfig(&opencode.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeOpencodeAnthropic:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformOpenCode,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = opencode.WithSessionHeader(transformer)

		return ch, nil
	case channel.TypeOpencodeResponses:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := responses.NewOutboundTransformerWithConfig(&responses.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = opencode.WithSessionHeader(transformer)

		return ch, nil
	case channel.TypeOpencode:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := openai.NewOutboundTransformerWithConfig(&openai.Config{
			PlatformType:   openai.PlatformOpenAI,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = opencode.WithSessionHeader(transformer)

		return ch, nil
	case channel.TypeCommandcode:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := openai.NewOutboundTransformerWithConfig(&openai.Config{
			PlatformType:   openai.PlatformOpenAI,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeCodex, channel.TypeFenno:
		transport := primaryEndpointTransport(c, llm.APIFormatOpenAIResponse.String())
		transformer, err := svc.buildCodexOutbound(c, ch, c.BaseURL, transport, "", httpClient)
		if err != nil {
			return nil, fmt.Errorf("failed to create codex outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeGithubCopilot:
		// GitHub Copilot requires OAuth credentials with device flow
		if !c.Credentials.IsOAuth() {
			return nil, fmt.Errorf("missing oauth credentials for channel %s", c.Name)
		}

		tokens, err := svc.assembleOAuthTokenProvider(c, ch,
			func(entry *objects.NamedOAuthCredentials, onRefreshed func(ctx context.Context, refreshed *oauth.OAuthCredentials) error) (oauth.TokenGetter, AutoRefresher, error) {
				p, err := copilot.NewTokenProvider(copilot.TokenProviderParams{
					Credentials: entry.Credentials,
					HTTPClient:  httpClient,
					OnRefreshed: onRefreshed,
				})
				if err != nil {
					return nil, nil, err
				}

				return copilotTokenGetterAdapter{provider: p}, p, nil
			})
		if err != nil {
			return nil, fmt.Errorf("failed to build github_copilot token providers for channel %s: %w", c.Name, err)
		}

		// Create the Copilot outbound transformer with LiteLLM headers
		transformer, err := copilot.NewOutboundTransformer(copilot.OutboundTransformerParams{
			TokenProvider: tokens,
			BaseURL:       c.BaseURL,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create github_copilot outbound transformer: %w", err)
		}
		ch.Outbound = transformer
		svc.setupAutoRefresh(ch, tokens, oauth.AutoRefreshOptions{
			Interval:      5 * time.Minute,
			RefreshBefore: 5 * time.Minute,
		})

		return ch, nil
	case channel.TypeOpenai, channel.TypeZenmux, channel.TypeAtlascloud, channel.TypeDeepinfra, channel.TypeQiniu,
		channel.TypePpio, channel.TypeSiliconflow,
		channel.TypeVercel, channel.TypeAihubmix, channel.TypeBurncloud, channel.TypeGithub,
		channel.TypeEvolink, channel.TypeGroq, channel.TypeCloudflare:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := openai.NewOutboundTransformerWithConfig(&openai.Config{
			PlatformType:   openai.PlatformOpenAI,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeZenmuxVideo:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := zenmuxtransformer.NewOutboundTransformerWithConfig(&zenmuxtransformer.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create ZenMux video outbound transformer: %w", err)
		}
		ch.Outbound = transformer
		return ch, nil
	case channel.TypeMinimax:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := minimax.NewOutboundTransformerWithConfig(&minimax.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create MiniMax outbound transformer: %w", err)
		}
		ch.Outbound = transformer
		return ch, nil
	case channel.TypeOpenaiResponses:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := responses.NewOutboundTransformerWithConfig(&responses.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
			Transport:      primaryEndpointTransport(c, llm.APIFormatOpenAIResponse.String()),
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeGemini, channel.TypeZenmuxGemini:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := gemini.NewOutboundTransformerWithConfig(gemini.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeGeminiVertex:
		transformer, err := newVertexOutbound(ch, c.BaseURL, "")
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeJina:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := jina.NewOutboundTransformerWithConfig(&jina.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeTypesafe:
		apiKeyProvider, err := getAPIKeyProvider(ch)
		if err != nil {
			return nil, err
		}
		transformer, err := typesafe.NewOutboundTransformerWithConfig(&typesafe.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeAntigravity:
		source, err := newRotatingOAuthTokenProvider(ch, antigravityCredentialEntries(c), c.Name,
			func(entry *objects.NamedOAuthCredentials) (oauth.TokenGetter, AutoRefresher, error) {
				if entry.Credentials == nil || entry.Credentials.RefreshToken == "" {
					return nil, nil, errors.New("antigravity credential has no refresh token")
				}

				// Preserve persisted tokens across channel reloads for every entry,
				// without mutating the channel's credential snapshot.
				creds := *entry.Credentials
				if creds.ClientID == "" {
					creds.ClientID = antigravity.ClientID
				}
				if len(creds.Scopes) == 0 {
					creds.Scopes = antigravity.Scopes
				}

				p := antigravity.NewTokenProvider(oauth.TokenProviderParams{
					Credentials: &creds,
					HTTPClient:  httpClient,
					OnRefreshed: svc.onOAuthEntryRefreshed(c, entry.ID),
				})

				return p, p, nil
			})
		if err != nil {
			return nil, fmt.Errorf("failed to build antigravity token providers for channel %s: %w", c.Name, err)
		}

		transformer, err := antigravity.NewTransformer(
			antigravity.Config{BaseURL: c.BaseURL},
			antigravity.WithHTTPClient(httpClient),
			antigravity.WithCredentialSource(source),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create antigravity outbound transformer: %w", err)
		}

		ch.Outbound = transformer
		svc.setupAutoRefresh(ch, source, oauth.AutoRefreshOptions{})

		return ch, nil
	case channel.TypeOllama:
		// Ollama is often used locally without an API key, but may also be configured with one.
		// The apiKeyOverride branch covers the channel key test flow, which supplies a key
		// even when the channel has no stored enabled keys.
		// A nil provider is intentional: the Ollama transformer omits Authorization
		// when APIKeyProvider is nil. getAPIKeyProvider returns an error in that
		// case, so it is only called when a key is actually available.
		var apiKeyProvider auth.APIKeyProvider
		if len(ch.cachedEnabledAPIKeys) > 0 || ch.apiKeyOverride != "" {
			provider, err := getAPIKeyProvider(ch)
			if err != nil {
				return nil, err
			}
			apiKeyProvider = provider
		}

		transformer, err := ollama.NewOutboundTransformerWithConfig(&ollama.Config{
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create ollama outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	case channel.TypeOllamaAnthropic:
		// Ollama with Anthropic Messages API format, using Bearer token auth.
		// Mirrors the TypeOllama key handling: optional for local no-auth deployments,
		// but still honors apiKeyOverride (e.g. channel key test flow) when no keys are stored.
		// A nil provider is intentional: the Anthropic transformer skips the API key
		// header when APIKeyProvider is nil.
		var apiKeyProvider auth.APIKeyProvider
		if len(ch.cachedEnabledAPIKeys) > 0 || ch.apiKeyOverride != "" {
			provider, err := getAPIKeyProvider(ch)
			if err != nil {
				return nil, err
			}
			apiKeyProvider = provider
		}

		transformer, err := anthropic.NewOutboundTransformerWithConfig(&anthropic.Config{
			Type:           anthropic.PlatformOllama,
			BaseURL:        c.BaseURL,
			APIKeyProvider: apiKeyProvider,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create ollama anthropic outbound transformer: %w", err)
		}

		ch.Outbound = transformer

		return ch, nil
	default:
		return nil, errors.New("unknown channel type")
	}
}

// Vertex project IDs and regions are interpolated into the upstream request path,
// so they are validated against the same patterns the form uses. Google project
// IDs may contain dots, underscores and dashes; regions may contain dashes.
var vertexResourceSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func validVertexResourceSegment(value string) bool {
	return vertexResourceSegmentPattern.MatchString(strings.TrimSpace(value))
}

// ValidateVertexAPIKeys rejects Vertex credential sets that cannot produce a
// usable request URL. It is enforced on create and update so an invalid triple
// never reaches the database: outbound construction also rejects them, and a
// channel that fails there is skipped during cache reload, which would make a
// successfully saved channel silently disappear from routing.
//
// Duplicate API keys are rejected when they carry different bindings: the
// runtime looks a key up to find its project and region, so two entries sharing
// a key would always resolve to whichever comes first.
func ValidateVertexAPIKeys(channelType channel.Type, credentials objects.ChannelCredentials) error {
	if err := validateVertexServiceAccounts(channelType, credentials); err != nil {
		return err
	}
	if len(credentials.VertexAPIKeys) == 0 {
		return nil
	}

	// Vertex bindings only mean something on a Vertex channel. Allowing them
	// elsewhere would let a Vertex key be selected for an unrelated provider and
	// sent upstream as that provider's credential.
	if channelType != channel.TypeGeminiVertex {
		return fmt.Errorf("vertex api keys are only supported by %s channels", channel.TypeGeminiVertex)
	}

	bindings := make(map[string]objects.VertexAPIKey, len(credentials.VertexAPIKeys))

	for _, credential := range credentials.VertexAPIKeys {
		apiKey := strings.TrimSpace(credential.APIKey)
		projectID := strings.TrimSpace(credential.ProjectID)
		region := strings.TrimSpace(credential.Region)

		if apiKey == "" || projectID == "" || region == "" {
			return errors.New("vertex api key, project ID, and region are all required")
		}

		if !validVertexResourceSegment(projectID) {
			return fmt.Errorf("vertex project ID %q is not a valid Google project ID", projectID)
		}

		if !validVertexResourceSegment(region) {
			return fmt.Errorf("vertex region %q is not a valid Google region", region)
		}

		if existing, found := bindings[apiKey]; found {
			if strings.TrimSpace(existing.ProjectID) != projectID || strings.TrimSpace(existing.Region) != region {
				return fmt.Errorf("vertex api key is bound to both %s/%s and %s/%s", existing.ProjectID, existing.Region, projectID, region)
			}

			continue
		}

		bindings[apiKey] = objects.VertexAPIKey{ProjectID: projectID, Region: region}
	}

	return nil
}

// vertexServiceBaseURL reduces a channel Base URL to the Vertex service root.
// Channels configured before per-key projects stored the full
// "/v1/projects/<project>/locations/<region>" path in the Base URL, and the
// per-key project and region replace it. Trimming that path keeps such an existing
// channel from producing a URL that carries two projects.
func vertexServiceBaseURL(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")

	if idx := strings.Index(trimmed, "/projects/"); idx >= 0 {
		trimmed = trimmed[:idx]
	}

	for _, version := range []string{"/v1beta1", "/v1beta", "/v1"} {
		trimmed = strings.TrimSuffix(trimmed, version)
	}
	return trimmed
}

func isOAuthJSON(s string) bool {
	trimmed := strings.TrimSpace(s)
	return strings.HasPrefix(trimmed, "{") && strings.Contains(s, "access_token")
}

func extractProjectIDFromAntigravityCreds(apiKey string) (string, error) {
	parts := strings.Split(apiKey, "|")
	if len(parts) >= 2 {
		return parts[1], nil
	}
	return "", errors.New("api key does not contain project ID (expected format: \"<refreshToken>|<projectID>\")")
}

// GetModelEntries returns all models this channel can handle, RequestModel -> Entry
// This unifies:
// - SupportedModels (direct models)
// - ExtraModelPrefix (prefixed models)
// - AutoTrimedModelPrefixes (auto-trimmed models)
// - ModelMappings (mapped models)
// The result is cached for performance.
//
// WARNING: The returned map is internal cached state.
// DO NOT modify the returned map or its ChannelModelEntry values.
// Modifications will not persist and may cause data inconsistency.
func (ch *Channel) GetModelEntries() map[string]ChannelModelEntry {
	// Return cached result if available
	if ch.cachedModelEntries != nil {
		return ch.cachedModelEntries
	}

	entries := make(map[string]ChannelModelEntry)

	// 1. Direct models from SupportedModels
	for _, model := range ch.SupportedModels {
		if _, exists := entries[model]; !exists {
			entries[model] = ChannelModelEntry{
				RequestModel: model,
				ActualModel:  model,
				Source:       "direct",
			}
		}
	}

	if ch.Settings == nil {
		ch.cachedModelEntries = entries
		return entries
	}

	// 2. Prefixed models (ExtraModelPrefix)
	if ch.Settings.ExtraModelPrefix != "" {
		prefix := ch.Settings.ExtraModelPrefix
		for _, model := range ch.SupportedModels {
			prefixedModel := prefix + "/" + model
			if _, exists := entries[prefixedModel]; !exists {
				entries[prefixedModel] = ChannelModelEntry{
					RequestModel: prefixedModel,
					ActualModel:  model,
					Source:       "prefix",
				}
			}
		}
	}

	// 3. Auto-trimmed models (AutoTrimedModelPrefixes)
	for _, prefix := range ch.Settings.AutoTrimedModelPrefixes {
		if prefix == "" {
			continue
		}

		prefix += "/"
		for _, model := range ch.SupportedModels {
			// Only process models that have the prefix
			if after, ok := strings.CutPrefix(model, prefix); ok {
				trimmedModel := after
				if _, exists := entries[trimmedModel]; !exists {
					entries[trimmedModel] = ChannelModelEntry{
						RequestModel: trimmedModel,
						ActualModel:  model,
						Source:       "auto_trim",
					}
				}
			}
		}
	}

	// 4. Model mappings
	for _, mapping := range ch.Settings.ModelMappings {
		// Only add if the target model is supported
		if slices.Contains(ch.SupportedModels, mapping.To) {
			if _, exists := entries[mapping.From]; !exists {
				entries[mapping.From] = ChannelModelEntry{
					RequestModel: mapping.From,
					ActualModel:  mapping.To,
					Source:       "mapping",
				}
				// When hideMappedModels is enabled, remove all entries that resolve
				// to the mapped target model (mapping.To), except for mapping entries
				// themselves. This covers direct, prefixed, and auto-trimmed variants,
				// since they are all alternative access paths to the same underlying model.
				if ch.Settings.HideMappedModels {
					for key, entry := range entries {
						if entry.ActualModel == mapping.To && entry.Source != "mapping" {
							delete(entries, key)
						}
					}
				}
			}
		}
	}

	// 5. Hide original models if configured
	// When hideOriginalModels is enabled, remove direct models from the entries
	// This allows only transformed models (prefix, auto_trim, mapping) to be exposed
	if ch.Settings.HideOriginalModels {
		for key, entry := range entries {
			if entry.Source == "direct" {
				delete(entries, key)
			}
		}
	}

	// 6. Lowercase model IDs if configured
	// When enabled, the matching keys (RequestModel) are lowercased so that
	// models with different casing can match across channels for failover.
	// ActualModel is NOT changed — the provider must receive the original casing.
	if ch.Settings.LowercaseModelID {
		// If two entries collide after lowercasing (e.g., "GPT-4" and "gpt-4"),
		// the one with higher source priority wins: direct > auto_trim > mapping > prefix.
		lowercased := make(map[string]ChannelModelEntry, len(entries))
		for key, entry := range entries {
			lowerKey := strings.ToLower(key)
			entry.RequestModel = strings.ToLower(entry.RequestModel)
			if existing, exists := lowercased[lowerKey]; !exists || sourcePriority[entry.Source] > sourcePriority[existing.Source] {
				lowercased[lowerKey] = entry
			}
		}
		entries = lowercased
	}

	ch.cachedModelEntries = entries

	return entries
}

// GetDirectModelEntries returns the direct models this channel can handle.
// This is used for testing purposes where we need to see all available models
// regardless of the HideOriginalModels setting.
// The difference from GetModelEntries is that this method does NOT filter out
// direct models when HideOriginalModels is enabled.
func (ch *Channel) GetDirectModelEntries() map[string]ChannelModelEntry {
	entries := make(map[string]ChannelModelEntry)

	for _, model := range ch.SupportedModels {
		if _, exists := entries[model]; !exists {
			entries[model] = ChannelModelEntry{
				RequestModel: model,
				ActualModel:  model,
				Source:       "direct",
			}
		}
	}

	// Prefixed models (ExtraModelPrefix), consistent with GetModelEntries.
	if ch.Settings == nil {
		return entries
	}

	if ch.Settings.ExtraModelPrefix != "" {
		prefix := ch.Settings.ExtraModelPrefix
		for _, model := range ch.SupportedModels {
			prefixedModel := prefix + "/" + model
			if _, exists := entries[prefixedModel]; !exists {
				entries[prefixedModel] = ChannelModelEntry{
					RequestModel: prefixedModel,
					ActualModel:  model,
					Source:       "prefix",
				}
			}
		}
	}

	// Auto-trimmed models (AutoTrimedModelPrefixes), consistent with GetModelEntries.
	for _, prefix := range ch.Settings.AutoTrimedModelPrefixes {
		if prefix == "" {
			continue
		}

		prefix += "/"
		for _, model := range ch.SupportedModels {
			if after, ok := strings.CutPrefix(model, prefix); ok {
				trimmedModel := after
				if _, exists := entries[trimmedModel]; !exists {
					entries[trimmedModel] = ChannelModelEntry{
						RequestModel: trimmedModel,
						ActualModel:  model,
						Source:       "auto_trim",
					}
				}
			}
		}
	}

	return entries
}

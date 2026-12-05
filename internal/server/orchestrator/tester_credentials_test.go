// 职责: 窄覆盖凭证测试的两条生产出站路径——无凭证（keyless）渠道的 TestChannel
// 出站不带任何认证头，以及 TestSingleAPIKey 对命名 OAuth entry 的显式选定。
// 关联文件:
//
//	internal/server/orchestrator/tester.go
//	internal/server/orchestrator/candidates.go
//	internal/server/biz/channel_llm.go
//	internal/server/biz/channel_oauth_provider.go
//	llm/transformer/anthropic/claudecode/outbound.go
//
// 注意事项:
//
//	setupTest 自带 authz 测试旁路，本文件不主张权限语义，只主张出站请求形状。
//	断言全部落在 httptest 合成端点收到的真实请求上，不读取内部选择状态。
package orchestrator

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
)

const (
	testerCredentialModel = "test-model"
	// testerCredentialAnthropicResponse is a minimal Anthropic message the
	// Claude Code transformer accepts as a non-streaming reply.
	testerCredentialAnthropicResponse = `{"id":"msg_test","type":"message","role":"assistant","model":"test-model","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	// testerCredentialOpenAIResponse is a minimal OpenAI chat completion reply.
	testerCredentialOpenAIResponse = `{"id":"chatcmpl-test","object":"chat.completion","created":1,"model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
)

// testerCredentialOpenAIBody is the subset of the Chat Completions payload the
// tester is expected to send.
type testerCredentialOpenAIBody struct {
	Model    string            `json:"model"`
	Stream   *bool             `json:"stream"`
	Messages []json.RawMessage `json:"messages"`
}

// testerCredentialAnthropicBody is the subset of the Anthropic Messages payload
// the tester is expected to send.
type testerCredentialAnthropicBody struct {
	Model    string            `json:"model"`
	System   json.RawMessage   `json:"system"`
	Messages []json.RawMessage `json:"messages"`
}

// testerCredentialRequest is one request the synthetic upstream received.
type testerCredentialRequest struct {
	method string
	path   string
	query  url.Values
	header http.Header
	body   []byte
}

// authorization returns the raw Authorization header of the request.
func (r testerCredentialRequest) authorization() string {
	return r.header.Get("Authorization")
}

// testerCredentialRecorder records every upstream request so assertions run on
// what the production outbound actually sent.
type testerCredentialRecorder struct {
	mu       sync.Mutex
	requests []testerCredentialRequest
}

func (r *testerCredentialRecorder) record(req *http.Request) {
	body, _ := io.ReadAll(req.Body)

	r.mu.Lock()
	defer r.mu.Unlock()

	r.requests = append(r.requests, testerCredentialRequest{
		method: req.Method,
		path:   req.URL.Path,
		query:  req.URL.Query(),
		header: req.Header.Clone(),
		body:   body,
	})
}

// snapshot copies the recorded requests.
func (r *testerCredentialRecorder) snapshot() []testerCredentialRequest {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]testerCredentialRequest(nil), r.requests...)
}

// newTesterCredentialServer starts a synthetic upstream that records the request
// and replies with the given body.
func newTesterCredentialServer(
	t *testing.T,
	recorder *testerCredentialRecorder,
	contentType string,
	response string,
) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(server.Close)

	return server
}

// newTesterCredentialProcessor builds the production tester orchestrator wired
// to the in-memory ent client.
func newTesterCredentialProcessor(t *testing.T, ctx context.Context, client *ent.Client) *TestChannelOrchestrator {
	t.Helper()

	channelService, requestService, systemService, usageLogService := setupTestServices(t, client)
	require.NoError(t, systemService.SetChannelSetting(ctx, biz.SystemChannelSettings{
		TestSystemPrompt: "system prompt",
		TestUserPrompt:   "user prompt",
	}))
	require.NoError(t, systemService.SetRetryPolicy(ctx, &biz.RetryPolicy{}))

	protection := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{Ent: client})
	t.Cleanup(protection.Stop)

	return NewTestChannelOrchestrator(channelService, requestService, systemService, usageLogService, protection, httpclient.NewHttpClient())
}

// requireNoCredentialHeaders proves the request carries no authentication at
// all: no credential header and no bearer value hidden in another header.
func requireNoCredentialHeaders(t *testing.T, req testerCredentialRequest) {
	t.Helper()

	require.Empty(t, req.header.Get("Authorization"), "keyless channel must not send Authorization")
	require.Empty(t, req.header.Get("X-Api-Key"), "keyless channel must not send X-Api-Key")
	require.Empty(t, req.header.Get("X-Goog-Api-Key"), "keyless channel must not send X-Goog-Api-Key")

	for name, values := range req.header {
		for _, value := range values {
			require.False(t, strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "bearer "),
				"header %s must not carry a bearer credential", name)
		}
	}
}

// requireNoInternalRef proves no credential ref / sentinel leaks into the
// outbound request, in headers or body.
func requireNoInternalRef(t *testing.T, req testerCredentialRequest, refs ...string) {
	t.Helper()

	needles := append([]string{objects.OAuthCredentialRef}, refs...)
	for name, values := range req.header {
		for _, value := range values {
			for _, needle := range needles {
				require.NotContains(t, value, needle, "header %s leaked credential ref %q", name, needle)
			}
		}
	}

	for _, needle := range needles {
		require.NotContains(t, string(req.body), needle, "request body leaked credential ref %q", needle)
	}
}

// TestChannelTesterCredentials_KeylessOpenAICompatibleSendsNoAuthorization
// covers the F01 gap: a channel with no credential at all is tested through the
// real pipeline and the OpenAI-compatible outbound omits authentication instead
// of failing the request.
func TestChannelTesterCredentials_KeylessOpenAICompatibleSendsNoAuthorization(t *testing.T) {
	ctx, client := setupTest(t)
	ctx = contexts.WithProjectID(ctx, createTestProject(t, ctx, client).ID)

	recorder := &testerCredentialRecorder{}
	server := newTesterCredentialServer(t, recorder, "application/json", testerCredentialOpenAIResponse)

	ch, err := client.Channel.Create().
		SetType(channel.TypeOpenai).
		SetName("keyless openai compatible").
		SetBaseURL(server.URL + "/v1").
		SetCredentials(objects.ChannelCredentials{}).
		SetSupportedModels([]string{testerCredentialModel}).
		SetDefaultTestModel(testerCredentialModel).
		Save(ctx)
	require.NoError(t, err)

	processor := newTesterCredentialProcessor(t, ctx, client)
	result, err := processor.TestChannel(ctx, objects.GUID{Type: "Channel", ID: ch.ID}, nil, nil)
	require.NoError(t, err)
	require.True(t, result.Success, "keyless channel test must succeed, got: %s", lo.FromPtr(result.Error))
	require.Equal(t, "hello", lo.FromPtr(result.Message))

	requests := recorder.snapshot()
	require.Len(t, requests, 1)

	req := requests[0]
	require.Equal(t, http.MethodPost, req.method)
	require.Equal(t, "/v1/chat/completions", req.path)
	requireNoCredentialHeaders(t, req)

	var body testerCredentialOpenAIBody
	require.NoError(t, json.Unmarshal(req.body, &body))
	require.Equal(t, testerCredentialModel, body.Model)
	require.NotNil(t, body.Stream)
	require.False(t, *body.Stream, "the tester must send a non-streaming request")
	require.NotEmpty(t, body.Messages)
}

// TestChannelTesterCredentials_KeylessClaudeCodeRelaySendsNoAuthorization
// covers the OAuth-family flavour of the same gap: a Claude Code third-party
// relay with no credential builds (its outbound tolerates an empty token) and
// reaches the /messages surface without an Authorization header.
func TestChannelTesterCredentials_KeylessClaudeCodeRelaySendsNoAuthorization(t *testing.T) {
	ctx, client := setupTest(t)
	ctx = contexts.WithProjectID(ctx, createTestProject(t, ctx, client).ID)

	recorder := &testerCredentialRecorder{}
	server := newTesterCredentialServer(t, recorder, "application/json", testerCredentialAnthropicResponse)

	ch, err := client.Channel.Create().
		SetType(channel.TypeClaudecode).
		SetName("keyless claude code relay").
		SetBaseURL(server.URL + "/v1").
		SetCredentials(objects.ChannelCredentials{}).
		SetSupportedModels([]string{testerCredentialModel}).
		SetDefaultTestModel(testerCredentialModel).
		Save(ctx)
	require.NoError(t, err)

	processor := newTesterCredentialProcessor(t, ctx, client)
	result, err := processor.TestChannel(ctx, objects.GUID{Type: "Channel", ID: ch.ID}, nil, nil)
	require.NoError(t, err)
	require.True(t, result.Success, "keyless claude code relay test must succeed, got: %s", lo.FromPtr(result.Error))
	require.Equal(t, "hello", lo.FromPtr(result.Message))

	requests := recorder.snapshot()
	require.Len(t, requests, 1)

	req := requests[0]
	require.Equal(t, http.MethodPost, req.method)
	require.Equal(t, "/v1/messages", req.path)
	requireNoCredentialHeaders(t, req)
	requireNoInternalRef(t, req)

	var body testerCredentialAnthropicBody
	require.NoError(t, json.Unmarshal(req.body, &body))
	require.Equal(t, testerCredentialModel, body.Model)
	require.NotEmpty(t, body.Messages)
	require.NotEmpty(t, body.System, "Claude Code transformer must inject its system prompt")
}

// TestChannelTesterCredentials_TestChannelNeverSendsOAuthEntryRef proves the
// unnamed TestChannel path over a multi-entry OAuth channel authenticates with
// a real access token and never forwards an internal credential ref.
func TestChannelTesterCredentials_TestChannelNeverSendsOAuthEntryRef(t *testing.T) {
	ctx, client := setupTest(t)
	ctx = contexts.WithProjectID(ctx, createTestProject(t, ctx, client).ID)

	recorder := &testerCredentialRecorder{}
	server := newTesterCredentialServer(t, recorder, "application/json", testerCredentialAnthropicResponse)

	ch, err := client.Channel.Create().
		SetType(channel.TypeClaudecode).
		SetName("multi entry oauth").
		SetBaseURL(server.URL + "/v1").
		SetCredentials(objects.ChannelCredentials{OAuths: []objects.NamedOAuthCredentials{
			{
				ID:          "oauth-entry-a",
				Name:        "work",
				Credentials: &objects.OAuthCredentials{AccessToken: "synthetic-token-a", RefreshToken: "synthetic-refresh-a", ExpiresAt: time.Now().Add(time.Hour)},
			},
			{
				ID:          "oauth-entry-b",
				Name:        "personal",
				Credentials: &objects.OAuthCredentials{AccessToken: "synthetic-token-b", RefreshToken: "synthetic-refresh-b", ExpiresAt: time.Now().Add(time.Hour)},
			},
		}}).
		SetSupportedModels([]string{testerCredentialModel}).
		SetDefaultTestModel(testerCredentialModel).
		Save(ctx)
	require.NoError(t, err)

	processor := newTesterCredentialProcessor(t, ctx, client)
	result, err := processor.TestChannel(ctx, objects.GUID{Type: "Channel", ID: ch.ID}, nil, nil)
	require.NoError(t, err)
	require.True(t, result.Success, "multi-entry oauth channel test must succeed, got: %s", lo.FromPtr(result.Error))

	requests := recorder.snapshot()
	require.Len(t, requests, 1)

	req := requests[0]
	require.Equal(t, "/v1/messages", req.path)
	requireNoInternalRef(t, req, "oauth-entry-a", "oauth-entry-b")
	require.Contains(t, []string{
		"Bearer synthetic-token-a",
		"Bearer synthetic-token-b",
	}, req.authorization(), "the request must authenticate with a real access token")
}

// TestChannelTesterCredentials_TestSingleAPIKeyForcesNamedOAuthEntry covers the
// F02 gap: TestSingleAPIKey pins one named OAuth entry, so the outbound carries
// exactly that entry's token and the other entry is never exercised.
func TestChannelTesterCredentials_TestSingleAPIKeyForcesNamedOAuthEntry(t *testing.T) {
	ctx, client := setupTest(t)
	ctx = contexts.WithProjectID(ctx, createTestProject(t, ctx, client).ID)

	recorder := &testerCredentialRecorder{}
	server := newTesterCredentialServer(t, recorder, "application/json", testerCredentialAnthropicResponse)

	ch, err := client.Channel.Create().
		SetType(channel.TypeClaudecode).
		SetName("forced oauth entry").
		SetBaseURL(server.URL + "/v1").
		SetCredentials(objects.ChannelCredentials{OAuths: []objects.NamedOAuthCredentials{
			{
				ID:          "oauth-entry-a",
				Name:        "work",
				Credentials: &objects.OAuthCredentials{AccessToken: "synthetic-token-a", RefreshToken: "synthetic-refresh-a", ExpiresAt: time.Now().Add(time.Hour)},
			},
			{
				ID:          "oauth-entry-b",
				Name:        "personal",
				Credentials: &objects.OAuthCredentials{AccessToken: "synthetic-token-b", RefreshToken: "synthetic-refresh-b", ExpiresAt: time.Now().Add(time.Hour)},
			},
		}}).
		SetSupportedModels([]string{testerCredentialModel}).
		SetDefaultTestModel(testerCredentialModel).
		Save(ctx)
	require.NoError(t, err)

	processor := newTesterCredentialProcessor(t, ctx, client)
	result, err := processor.TestSingleAPIKey(ctx, objects.GUID{Type: "Channel", ID: ch.ID}, "oauth-entry-b", nil, nil)
	require.NoError(t, err)
	require.True(t, result.Success, "forced oauth entry test must succeed, got: %s", lo.FromPtr(result.Error))
	require.Equal(t, "personal", result.KeyPrefix, "the result must be labelled with the entry name")

	requests := recorder.snapshot()
	require.Len(t, requests, 1, "exactly the selected credential is exercised")

	req := requests[0]
	require.Equal(t, http.MethodPost, req.method)
	require.Equal(t, "/v1/messages", req.path)
	require.Equal(t, "Bearer synthetic-token-b", req.authorization())
	require.NotContains(t, req.authorization(), "synthetic-token-a")
	require.Equal(t, "true", req.query.Get("beta"), "the Claude Code transformer must add its beta query parameter")
	requireNoInternalRef(t, req, "oauth-entry-a", "oauth-entry-b")

	var body testerCredentialAnthropicBody
	require.NoError(t, json.Unmarshal(req.body, &body))
	require.Equal(t, testerCredentialModel, body.Model)
	require.NotEmpty(t, body.Messages)
}

// TestChannelTesterCredentials_TestSingleAPIKeyRejectsUnknownRefWithoutTransport
// pins the fail-closed guard: a ref that is not configured is rejected before
// any upstream call, so a typo cannot silently test some other credential.
func TestChannelTesterCredentials_TestSingleAPIKeyRejectsUnknownRefWithoutTransport(t *testing.T) {
	ctx, client := setupTest(t)
	ctx = contexts.WithProjectID(ctx, createTestProject(t, ctx, client).ID)

	recorder := &testerCredentialRecorder{}
	server := newTesterCredentialServer(t, recorder, "application/json", testerCredentialAnthropicResponse)

	ch, err := client.Channel.Create().
		SetType(channel.TypeClaudecode).
		SetName("unknown oauth ref").
		SetBaseURL(server.URL + "/v1").
		SetCredentials(objects.ChannelCredentials{OAuths: []objects.NamedOAuthCredentials{
			{
				ID:          "oauth-entry-a",
				Name:        "work",
				Credentials: &objects.OAuthCredentials{AccessToken: "synthetic-token-a", RefreshToken: "synthetic-refresh-a", ExpiresAt: time.Now().Add(time.Hour)},
			},
		}}).
		SetSupportedModels([]string{testerCredentialModel}).
		SetDefaultTestModel(testerCredentialModel).
		Save(ctx)
	require.NoError(t, err)

	processor := newTesterCredentialProcessor(t, ctx, client)
	_, err = processor.TestSingleAPIKey(ctx, objects.GUID{Type: "Channel", ID: ch.ID}, "oauth-entry-unknown", nil, nil)
	require.ErrorContains(t, err, "not configured")
	require.Empty(t, recorder.snapshot(), "an unknown credential ref must not reach the upstream")
}

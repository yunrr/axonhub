// 职责: 校验已完成请求的正文在外置文件存储落盘后，经真实 preview handler 仍能读回原始内容。
// 关联文件:
//
//	internal/server/api/request_live.go
//	internal/server/biz/request.go
//	internal/server/biz/data_storage.go
//
// 遵循的 Rules:
//
//	.agents/rules/go-general.md
//
// 注意事项:
//
//	断言真实正文相等，不能只断言空数组充当“已解析”。
//	`{"_ext":1}` 标记只能出现在请求行，不能作为正文返回给客户端。
//	只使用 SQLite 内存库与本地临时目录，不连接真实存储或 HTTP provider。

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/datastorage"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
)

// externalPreviewChunk 是一段合成的流式正文，刻意带 annotation 以证明外部正文
// 不仅长度正确，内容也逐字节保留。
const externalPreviewChunk = `{"id":"chatcmpl-external","object":"chat.completion.chunk","model":"sonar-deep-research","choices":[{"index":0,"delta":{"content":"Source","annotations":[{"type":"url_citation","start_index":0,"end_index":6,"url_citation":{"url":"https://example.invalid/result","title":"Synthetic Result"}}]}}]}`

type externalPreviewSetup struct {
	client             *ent.Client
	ctx                context.Context
	router             *gin.Engine
	requestService     *biz.RequestService
	dataStorageService *biz.DataStorageService
	projectID          int
	dataStorage        *ent.DataStorage
}

// newExternalPreviewSetup 复用既有 preview 夹具形状，只是把完成请求指向一个
// 非主库的本地目录存储，让 canonical loader 走真实外置读取分支。
func newExternalPreviewSetup(t *testing.T) externalPreviewSetup {
	t.Helper()
	gin.SetMode(gin.TestMode)

	client := enttest.NewEntClient(t, "sqlite3", "file:"+t.Name()+"?mode=memory&_fk=1")
	t.Cleanup(func() { _ = client.Close() })

	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))

	systemService := biz.NewSystemService(biz.SystemServiceParams{
		CacheConfig: xcache.Config{Mode: xcache.ModeMemory},
		Ent:         client,
	})

	// 只开 chunks 落盘，关掉 response body，避免与本卡验的正文路径互相干扰。
	policy := biz.StoragePolicy{StoreChunks: true, StoreResponseBody: false}
	require.NoError(t, systemService.SetStoragePolicy(ctx, &policy))

	directory := t.TempDir()
	ds := client.DataStorage.Create().
		SetName("external-preview").
		SetDescription("external preview test").
		SetPrimary(false).
		SetType(datastorage.TypeFs).
		SetSettings(&objects.DataStorageSettings{Directory: &directory}).
		SetStatus(datastorage.StatusActive).
		SaveX(ctx)

	project := client.Project.Create().SetName("external-preview").SetDescription("d").SaveX(ctx)

	requestService, dataStorageService := newPreviewRequestService(client, systemService)
	handlers := NewRequestPreviewHandlers(RequestPreviewHandlersParams{
		RequestService:     requestService,
		LiveStreamRegistry: biz.NewLiveStreamRegistry(),
	})

	return externalPreviewSetup{
		client:             client,
		ctx:                ctx,
		router:             newPreviewRouter(client, project.ID, handlers),
		requestService:     requestService,
		dataStorageService: dataStorageService,
		projectID:          project.ID,
		dataStorage:        ds,
	}
}

// createExternalStreamRequest 建一条仍在处理中的流式请求，由真实 finalize 写入
// 外置 chunks，避免测试自己拼 `{"_ext":1}` 绕过生产写路径。
func (s externalPreviewSetup) createExternalStreamRequest(t *testing.T) *ent.Request {
	t.Helper()

	return s.client.Request.Create().
		SetProjectID(s.projectID).
		SetModelID("m1").
		SetFormat("openai/chat.completion").
		SetSource("api").
		SetStatus(request.StatusProcessing).
		SetStream(true).
		SetClientIP("").
		SetDataStorageID(s.dataStorage.ID).
		SetRequestHeaders(objects.JSONRawMessage(`{}`)).
		SetRequestBody(objects.JSONRawMessage(`{}`)).
		SaveX(s.ctx)
}

func (s externalPreviewSetup) finalizeWithChunk(t *testing.T, req *ent.Request) {
	t.Helper()

	require.NoError(t, s.requestService.UpdateRequestFinalized(
		s.ctx, req, request.StatusCompleted, "",
		nil, nil, nil,
		&httpclient.StreamEvent{Type: "message", Data: []byte(externalPreviewChunk)},
	))
}

// objectKey 使用生产同款 key 构造函数，保证测试与实现一致。
func (s externalPreviewSetup) objectKey(requestID int) string {
	return biz.GenerateResponseChunksKey(s.projectID, requestID)
}

// TestRequestPreviewExternalStorageReturnsPersistedContent 覆盖 F10 主路径：
// 真实 finalize 把正文写进本地文件存储、请求行只留标记，随后另建 service 实例
// 模拟重启（live registry 为空），preview handler 必须返回精确原始正文。
func TestRequestPreviewExternalStorageReturnsPersistedContent(t *testing.T) {
	setup := newExternalPreviewSetup(t)
	req := setup.createExternalStreamRequest(t)

	setup.finalizeWithChunk(t, req)

	// 生产写路径确实把正文挪到外置对象，请求行上只剩标记。
	stored := setup.client.Request.GetX(setup.ctx, req.ID)
	require.Len(t, stored.ResponseChunks, 1, "precondition: the row keeps only the external marker")
	require.JSONEq(t, string(biz.ExternalResponseChunksMarker[0]), string(stored.ResponseChunks[0]),
		"precondition: the stored row chunk is the external marker")

	payload, err := setup.dataStorageService.LoadData(setup.ctx, setup.dataStorage, setup.objectKey(req.ID))
	require.NoError(t, err, "the external object must exist under the documented key")
	require.NotEmpty(t, payload)

	// 模拟重启：重建 system/storage/service 层与 registry，进程内已无 live buffer。
	restartSystem := biz.NewSystemService(biz.SystemServiceParams{
		CacheConfig: xcache.Config{Mode: xcache.ModeMemory},
		Ent:         setup.client,
	})
	restartRequestService, _ := newPreviewRequestService(setup.client, restartSystem)
	restartHandlers := NewRequestPreviewHandlers(RequestPreviewHandlersParams{
		RequestService:     restartRequestService,
		LiveStreamRegistry: biz.NewLiveStreamRegistry(),
	})
	restarted := newPreviewRouter(setup.client, setup.projectID, restartHandlers)

	body := performStaticPreview(t, restarted, req.ID)
	require.Equal(t, "static-fetch", body.Mode)
	require.Len(t, body.ResponseChunks, 1)

	chunk := string(body.ResponseChunks[0])
	require.NotContains(t, chunk, `"_ext"`,
		"the external marker must never be returned as content")
	require.Contains(t, chunk, `"content":"Source"`, "the real upstream content must round-trip")
	require.Contains(t, chunk, `"url_citation"`, "annotation chunks must survive external storage")

	// 正文必须等于原始 chunk 的存储形态（event + data）。
	require.JSONEq(t, string(mustMarshalStoredChunk(t, externalPreviewChunk)), chunk)
}

// TestRequestPreviewExternalStorageMissingObjectFailsOpenAsEmpty 覆盖缺失对象：
// 请求行带标记、外置对象不存在时，canonical loader 的既有契约是降级为空正文，
// handler 仍返回 static-fetch，而不是把标记当内容，也不是 500。
func TestRequestPreviewExternalStorageMissingObjectFailsOpenAsEmpty(t *testing.T) {
	setup := newExternalPreviewSetup(t)
	req := setup.createExternalStreamRequest(t)

	// 不写外置对象，直接把行标成完成+标记，等价于对象已丢失/被清理。
	_, err := setup.client.Request.UpdateOneID(req.ID).
		SetStatus(request.StatusCompleted).
		SetResponseChunks(biz.ExternalResponseChunksMarker).
		Save(setup.ctx)
	require.NoError(t, err)

	body := performStaticPreview(t, setup.router, req.ID)
	require.Equal(t, "static-fetch", body.Mode)
	require.Empty(t, body.ResponseChunks,
		"a missing external object degrades to empty chunks, never the marker")
}

// TestRequestPreviewExternalStorageCorruptObjectFailsOpenAsEmpty 覆盖损坏对象：
// 外置文件不是合法 JSON 数组时同样不得冒充成功正文，必须降级为空。
func TestRequestPreviewExternalStorageCorruptObjectFailsOpenAsEmpty(t *testing.T) {
	setup := newExternalPreviewSetup(t)
	req := setup.createExternalStreamRequest(t)

	// 先走真实 finalize 生成合法对象与标记，再用真实 storage 写入损坏内容。
	setup.finalizeWithChunk(t, req)

	require.NoError(t, setup.dataStorageService.SaveData(
		setup.ctx, setup.dataStorage, setup.objectKey(req.ID), []byte(`{"not":"an array"`),
	))

	body := performStaticPreview(t, setup.router, req.ID)
	require.Equal(t, "static-fetch", body.Mode)
	require.Empty(t, body.ResponseChunks,
		"a corrupt external object degrades to empty chunks, never partial garbage")
}

// newPreviewRequestService 组装真实请求服务及其 storage 依赖。
func newPreviewRequestService(client *ent.Client, systemService *biz.SystemService) (*biz.RequestService, *biz.DataStorageService) {
	channelService := biz.NewChannelServiceForTest(client)
	usageLogService := biz.NewUsageLogService(client, systemService, channelService)
	dataStorageService := biz.NewDataStorageService(biz.DataStorageServiceParams{
		SystemService: systemService,
		CacheConfig:   xcache.Config{Mode: xcache.ModeMemory},
		Client:        client,
	})
	requestService := biz.NewRequestService(client, systemService.CacheConfig, systemService, usageLogService, dataStorageService, biz.NewLiveStreamRegistry())

	return requestService, dataStorageService
}

// newPreviewRouter 注入 ent client 与请求项目上下文，并注册真实 PreviewRequest handler。
func newPreviewRouter(client *ent.Client, projectID int, handlers *RequestPreviewHandlers) *gin.Engine {
	router := gin.New()
	router.Use(func(c *gin.Context) {
		requestCtx := ent.NewContext(c.Request.Context(), client)
		requestCtx = contexts.WithUser(requestCtx, &ent.User{ID: 1, IsOwner: true})
		requestCtx = contexts.WithProjectID(requestCtx, projectID)
		c.Request = c.Request.WithContext(requestCtx)
		c.Next()
	})
	router.GET("/admin/requests/:request_id/preview", handlers.PreviewRequest)

	return router
}

func performStaticPreview(t *testing.T, router http.Handler, requestID int) RequestPreviewFallbackResponse {
	t.Helper()

	resp := performPreviewRequest(t, router, requestID)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "application/json")

	var body RequestPreviewFallbackResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))

	return body
}

// mustMarshalStoredChunk 复刻生产外置 chunks 的存储形态（event + data），
// 避免测试里手写字面量随实现漂移。
func mustMarshalStoredChunk(t *testing.T, payload string) []byte {
	t.Helper()

	raw, err := json.Marshal(struct {
		Type string          `json:"event"`
		Data json.RawMessage `json:"data"`
	}{
		Type: "message",
		Data: json.RawMessage(payload),
	})
	require.NoError(t, err)

	return raw
}

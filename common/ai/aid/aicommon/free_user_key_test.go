package aicommon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yaklang/gorm"
	"github.com/yaklang/yaklang/common/consts"
	"github.com/yaklang/yaklang/common/schema"
	"github.com/yaklang/yaklang/common/utils"
	"github.com/yaklang/yaklang/common/utils/configtest"
	"github.com/yaklang/yaklang/common/yakgrpc/yakit"
	"github.com/yaklang/yaklang/common/yakgrpc/ypb"
)

// freeUserKeyTestEnv 给 free-user 替换回归提供一个完全隔离的环境：
// 独立内存数据库、注入的数据源、以及保存/恢复进程级 AI 运行时配置。
// 不读写 profile 库，不需要 YAKIT_HOME，也没有网络依赖。
type freeUserKeyTestEnv struct {
	db   *gorm.DB
	mu   sync.Mutex
	seen []string
}

func newFreeUserKeyTestEnv(t *testing.T) *freeUserKeyTestEnv {
	t.Helper()
	db, err := utils.CreateTempTestDatabaseInMemory()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	configtest.RequirePristine(t, db, nil)
	require.NoError(t, db.AutoMigrate(&schema.GeneralStorage{}).Error)

	previousDatabase := freeUserKeyDatabase
	t.Cleanup(func() { freeUserKeyDatabase = previousDatabase })
	freeUserKeyDatabase = func() *gorm.DB { return db }

	previousCached := yakit.GetCachedAIGlobalConfig()
	previousTiered := consts.GetTieredAIConfig()
	t.Cleanup(func() {
		yakit.SetCachedAIGlobalConfigForTest(previousCached)
		consts.SetTieredAIConfig(previousTiered)
	})
	return &freeUserKeyTestEnv{db: db}
}

func (e *freeUserKeyTestEnv) freeUserModel(name, baseURL string) *ypb.AIModelConfig {
	return &ypb.AIModelConfig{
		Provider: &ypb.ThirdPartyApplicationConfig{
			Type:    "aibalance",
			APIKey:  "free-user",
			BaseURL: baseURL,
		},
		ModelName: name,
	}
}

// seedBuiltinModels 写入一份"未登录"的默认配置：三层都是内置 free-user。
func (e *freeUserKeyTestEnv) seedBuiltinModels(t *testing.T, baseURL string) *ypb.AIGlobalConfig {
	t.Helper()
	normalized, err := yakit.SetAIGlobalConfig(e.db, &ypb.AIGlobalConfig{
		Enabled:           true,
		RoutingPolicy:     "balance",
		IntelligentModels: []*ypb.AIModelConfig{e.freeUserModel("free-smart", baseURL)},
		LightweightModels: []*ypb.AIModelConfig{e.freeUserModel("free-fast", baseURL)},
		VisionModels:      []*ypb.AIModelConfig{e.freeUserModel("free-vision", baseURL)},
	})
	require.NoError(t, err)
	require.NoError(t, yakit.ApplyAIGlobalConfig(e.db, normalized))
	return normalized
}

func (e *freeUserKeyTestEnv) record(auth string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seen = append(e.seen, auth)
}

func (e *freeUserKeyTestEnv) authHeaders() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.seen...)
}

// TestFreeUserAPIKeyReplacementRegression 是进入 CI 的回归测试：
// 它锁定「内置 free-user 额度用尽后换成登录账号线上 Key」的全部契约。
//
// 覆盖范围：
//   - 未登录（KV 为空）时不替换
//   - 只有 typed 429 + pin 的路由仍是内置 free-user 才替换
//   - 只替换 type=aibalance 且 Key=free-user 的模型，用户自己的 Key 不碰
//   - 替换会同时刷新运行时 tier 配置（下一轮快照才能拿到新 Key）
//   - 重复触发是 no-op
//   - 成功的替换会发出一条不含 Key 内容的 ai_api_key_replaced 事件
func TestFreeUserAPIKeyReplacementRegression(t *testing.T) {
	env := newFreeUserKeyTestEnv(t)
	config := env.seedBuiltinModels(t, "")

	freeModel := config.GetIntelligentModels()[0]
	require.True(t, yakit.IsBuiltinFreeUserModel(freeModel))

	status429 := &AIHTTPStatusError{StatusCode: http.StatusTooManyRequests, Message: "token exhausted"}

	t.Run("未登录时不替换", func(t *testing.T) {
		require.NoError(t, yakit.SetKey(env.db, consts.OnlineLoginTokenKey, ""))
		replaced, err := ReplaceBuiltinFreeUserAPIKeyForPinnedModel(status429, freeModel)
		require.NoError(t, err)
		require.Empty(t, replaced)
		needs, err := yakit.HasBuiltinFreeUserAPIKey(env.db)
		require.NoError(t, err)
		require.True(t, needs, "没有线上 Key 时必须保留内置免费配置")
	})

	require.NoError(t, yakit.SetKey(env.db, consts.OnlineLoginTokenKey, "user-paid-key"))

	t.Run("触发条件", func(t *testing.T) {
		openAIModel := &ypb.AIModelConfig{
			Provider:  &ypb.ThirdPartyApplicationConfig{Type: "openai", APIKey: "own-key"},
			ModelName: "gpt-x",
		}
		ownAIBalanceModel := &ypb.AIModelConfig{
			Provider:  &ypb.ThirdPartyApplicationConfig{Type: "aibalance", APIKey: "own-aibalance-key"},
			ModelName: "own-light",
		}
		for _, tc := range []struct {
			name  string
			err   error
			model *ypb.AIModelConfig
		}{
			{"网络错误", utils.Error("dial tcp: i/o timeout"), freeModel},
			{"500", &AIHTTPStatusError{StatusCode: http.StatusInternalServerError}, freeModel},
			{"pin 的是自家 Key", status429, openAIModel},
			{"pin 的是自有 aibalance Key", status429, ownAIBalanceModel},
			{"pin 为空", status429, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				replaced, err := ReplaceBuiltinFreeUserAPIKeyForPinnedModel(tc.err, tc.model)
				require.NoError(t, err)
				require.Empty(t, replaced)
			})
		}
		needs, err := yakit.HasBuiltinFreeUserAPIKey(env.db)
		require.NoError(t, err)
		require.True(t, needs, "条件不满足时不能修改任何配置")
	})

	t.Run("只替换内置 free-user", func(t *testing.T) {
		openAI := &ypb.AIModelConfig{
			Provider:  &ypb.ThirdPartyApplicationConfig{Type: "openai", APIKey: "own-key"},
			ModelName: "gpt-x",
		}
		ownAIBalance := &ypb.AIModelConfig{
			Provider:  &ypb.ThirdPartyApplicationConfig{Type: "aibalance", APIKey: "own-aibalance-key"},
			ModelName: "own-light",
		}
		normalized, err := yakit.SetAIGlobalConfig(env.db, &ypb.AIGlobalConfig{
			Enabled:           true,
			RoutingPolicy:     "balance",
			IntelligentModels: []*ypb.AIModelConfig{config.GetIntelligentModels()[0], openAI},
			LightweightModels: []*ypb.AIModelConfig{ownAIBalance},
			VisionModels:      []*ypb.AIModelConfig{config.GetVisionModels()[0]},
		})
		require.NoError(t, err)
		require.NoError(t, yakit.ApplyAIGlobalConfig(env.db, normalized))

		replaced, err := ReplaceBuiltinFreeUserAPIKeyForPinnedModel(status429, normalized.GetIntelligentModels()[0])
		require.NoError(t, err)
		require.Len(t, replaced, 2, "只有 intelligent/vision 两层的内置 free-user 需要替换")
		require.ElementsMatch(t, []string{"free-smart", "free-vision"}, []string{replaced[0].Model, replaced[1].Model})
		for _, model := range replaced {
			require.Equal(t, "aibalance", model.Provider)
		}

		updated, err := yakit.GetAIGlobalConfig(env.db)
		require.NoError(t, err)
		require.Equal(t, "user-paid-key", updated.GetIntelligentModels()[0].GetProvider().GetAPIKey())
		require.Equal(t, "user-paid-key", updated.GetVisionModels()[0].GetProvider().GetAPIKey())
		require.Equal(t, "own-key", updated.GetIntelligentModels()[1].GetProvider().GetAPIKey())
		require.Equal(t, "own-aibalance-key", updated.GetLightweightModels()[0].GetProvider().GetAPIKey())

		// 运行时 tier 配置必须同步更新，否则下一轮 snapshot 还是旧 Key。
		require.Equal(t, "user-paid-key", consts.GetIntelligentAIConfigs()[0].GetProvider().GetAPIKey())
		require.Equal(t, "user-paid-key", consts.GetVisionAIConfigs()[0].GetProvider().GetAPIKey())

		needs, err := yakit.HasBuiltinFreeUserAPIKey(env.db)
		require.NoError(t, err)
		require.False(t, needs)

		// 再触发：已无 free-user，必须是 no-op（不会重复改写用户配置）。
		replacedAgain, err := ReplaceBuiltinFreeUserAPIKeyForPinnedModel(status429, normalized.GetIntelligentModels()[0])
		require.NoError(t, err)
		require.Empty(t, replacedAgain)
	})
}

// TestFreeUserAPIKeyReplacementRetryChain 用真实 HTTP 走完触发替换前后的两轮请求：
// 第一轮 pin 住 free-user 的请求 429 失败（只有一次请求，wrapper 不自己换 Key），
// 替换后运行时 tier 配置带上线上 Key，用新配置生成的回调第二次请求成功。
func TestFreeUserAPIKeyReplacementRetryChain(t *testing.T) {
	env := newFreeUserKeyTestEnv(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		env.record(auth)
		if auth == "Bearer free-user" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-AIBalance-Limit-Kind", "token")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"message":"free-user token exhausted"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()

	config := env.seedBuiltinModels(t, server.URL+"/v1/chat/completions")
	require.NoError(t, yakit.SetKey(env.db, consts.OnlineLoginTokenKey, "user-paid-key"))

	cfg := newConfig(context.Background())
	require.NoError(t, WithAIAutoRetry(1)(cfg))
	require.NoError(t, WithAIRetryWaitFunc(func(context.Context, time.Duration) error { return nil })(cfg))

	pinned := config.GetIntelligentModels()[0]
	require.True(t, yakit.IsBuiltinFreeUserModel(pinned))
	firstCallback, err := CreateCallbackFromConfigWithExtraOpts(pinned)
	require.NoError(t, err)

	_, err = cfg.wrapper(firstCallback, consts.TierIntelligent)(cfg, NewAIRequest("hello", WithAIRequest_DetachCheckpoint()))
	require.Error(t, err)
	require.True(t, IsAIHTTPStatusCodeError(err, http.StatusTooManyRequests), "loop 依赖 typed 429 判定, got: %v", err)
	require.Equal(t, []string{"Bearer free-user"}, env.authHeaders(), "wrapper 不应自己换 Key 重试")

	replaced, err := ReplaceBuiltinFreeUserAPIKeyForPinnedModel(err, pinned)
	require.NoError(t, err)
	require.Len(t, replaced, 3)

	// 下一轮 loop 会重新 snapshot 到这份运行时配置。
	nextModel := consts.GetIntelligentAIConfigs()[0]
	require.False(t, yakit.IsBuiltinFreeUserModel(nextModel))
	require.Equal(t, "user-paid-key", nextModel.GetProvider().GetAPIKey())
	nextCallback, err := CreateCallbackFromConfigWithExtraOpts(nextModel)
	require.NoError(t, err)

	rsp, err := cfg.wrapper(nextCallback, consts.TierIntelligent)(cfg, NewAIRequest("hello again", WithAIRequest_DetachCheckpoint()))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rsp.GetHTTPStatusCode())
	headers := env.authHeaders()
	require.Equal(t, []string{"Bearer free-user", "Bearer user-paid-key"}, headers)
}

// TestFreeUserAPIKeyReplacedEvent 确认配置变更事件的内容与脱敏约束。
func TestFreeUserAPIKeyReplacedEvent(t *testing.T) {
	var mu sync.Mutex
	var events []*schema.AiOutputEvent
	emitter := NewEmitter("test-free-user-key", func(e *schema.AiOutputEvent) (*schema.AiOutputEvent, error) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
		return e, nil
	})

	pinned := &ypb.AIModelConfig{
		Provider:  &ypb.ThirdPartyApplicationConfig{Type: "aibalance", APIKey: "free-user"},
		ModelName: "free-smart",
	}
	replaced := []FreeUserAPIKeyModel{
		{Provider: "aibalance", Model: "free-smart"},
		{Provider: "aibalance", Model: "free-vision"},
	}
	_, err := EmitFreeUserAPIKeyReplacedEvent(emitter, pinned, replaced)
	require.NoError(t, err)
	emitter.WaitForStream()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, events, 1)
	require.Equal(t, schema.EVENT_TYPE_AI_API_KEY_REPLACED, events[0].Type)
	require.NotContains(t, string(events[0].Content), "free-user", "事件不能携带 Key 内容")
	require.NotContains(t, string(events[0].Content), "user-paid-key")

	var payload FreeUserAPIKeyReplacedEvent
	require.NoError(t, json.Unmarshal(events[0].Content, &payload))
	require.Equal(t, consts.OnlineLoginTokenKey, payload.Source)
	require.Equal(t, "builtin_free_user_exhausted", payload.Reason)
	require.Equal(t, "aibalance", payload.Provider)
	require.ElementsMatch(t, []string{"free-smart", "free-vision"}, payload.Models)
	require.NotEmpty(t, payload.Message)

	// 没有替换发生时不上报噪音事件。
	before := len(events)
	_, err = EmitFreeUserAPIKeyReplacedEvent(emitter, pinned, nil)
	require.NoError(t, err)
	require.Len(t, events, before)
}

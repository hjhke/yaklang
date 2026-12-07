# free-user Key 自动替换 回归测试

## 调用链

![free-user 额度用尽后自动切换为登录账号的线上 Key](./ai-free-user-key-flow.svg)

## 行为契约

内置 aibalance 免费额度用尽（HTTP 429）时，系统把 AI 全局配置里仍为
`type=aibalance` 且 `apiKey=free-user` 的模型替换成前端登录后写入 profile KV
（`consts.OnlineLoginTokenKey`，即 `token-online`）的线上 Key，并发出一条
`ai_api_key_replaced` 事件告知用户。

判定与触发都在 ReAct 主循环里完成，不介入 `Config.wrapper` 的重试链路：

1. `exec.go` 在 `transactionErr != nil` 时调用 `replaceBuiltinFreeUserKey`；
2. `aicommon.ReplaceBuiltinFreeUserAPIKeyForPinnedModel` 要求
   `IsAIHTTPStatusCodeError(err, 429)` 且本轮 pin 的模型
   `yakit.IsBuiltinFreeUserModel`；
3. `aicommon.EnsureBuiltinFreeUserAPIKeyReplaced` 读 KV、替换配置并
   `ApplyAIGlobalConfig`，下一轮重新 snapshot 时自然使用新 Key；
4. 替换成功后发出事件，事件体不含任何 Key 内容。

## 测试隔离设计

回归测试不依赖真实 profile 库、不需要 `YAKIT_HOME`、不访问网络：

- `aicommon.SetFreeUserKeyDatabaseForTest(db)` 注入独立内存 SQLite；
- 进程级 AI 运行时配置（`yakit.GetCachedAIGlobalConfig` /
  `consts.GetTieredAIConfig`）在用例开始时保存、结束时恢复；
- `httptest` 只作为 provider 外部边界；未配置的调用直接失败。

因此这些用例可以直接进入 CI，也可以本地秒级重复执行。

## 快速回归

```sh
go test ./common/ai/aid/aicommon -count=1 -timeout=2m \
  -run '^(TestFreeUserAPIKeyReplacementRegression|TestFreeUserAPIKeyReplacementRetryChain|TestFreeUserAPIKeyReplacedEvent)$'

go test ./common/ai/aid/aireact/reactloops -count=1 -timeout=2m \
  -run '^TestReplaceBuiltinFreeUserKeyEmitsEvent$'
```

竞态检测（可选，`aicommon` 的 race 构建较慢）：

```sh
go test -race ./common/ai/aid/aicommon -count=1 -timeout=4m \
  -run '^(TestFreeUserAPIKeyReplacementRegression|TestFreeUserAPIKeyReplacementRetryChain)$'
```

## 用例覆盖

| 用例 | 断言 |
| --- | --- |
| `TestFreeUserAPIKeyReplacementRegression` | 未登录不替换；仅 typed 429 + 内置 free-user 路由触发；只替换 `aibalance`+`free-user`，用户自有 Key 不动；运行时 tier 配置同步刷新；重复触发是 no-op |
| `TestFreeUserAPIKeyReplacementRetryChain` | 第一轮 pin 住 free-user 的请求只发一次并返回 typed 429（wrapper 不自己换 Key），替换后用运行时配置发出的第二轮请求携带线上 Key 并成功 |
| `TestFreeUserAPIKeyReplacedEvent` | 事件类型/载荷，且事件体不含 Key 内容；无替换时不发噪音事件 |
| `TestReplaceBuiltinFreeUserKeyEmitsEvent` | 主循环触发路径确实发出且只发一次事件，非 429/非 free-user 不触发 |

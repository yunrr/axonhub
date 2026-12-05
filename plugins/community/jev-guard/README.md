# Jev 请求审查

AxonHub 插件。在 `onRequest(ctx, request)` 里调用 [Jev](https://docs.typesafe.ai/primitives/noul)（TypeSafe 的 System One 判别模型），按配置里的分类判断这段文本。判断发生在配额、模型权限、模型映射和选路之前，拦截不会打到上游。

接口地址默认是 `https://api.typesafe.ai/v1/systemone`，可以在「端点」里改成自建或代理的 System One 服务。改成别的主机后，宿主会按 manifest 的出站规则校验；启用或升级时要把对应规则一起勾上，否则请求发不出去。

判定后端有三种，由「判定后端」选择。默认仍然是 System One，升级不会改变已有行为。

| 判定后端 | 发出去的请求 | 端点 | 模型 |
| --- | --- | --- | --- |
| `systemone` | `POST` Jev 的 `questions` 结构 | 留空即默认地址 | 留空用 `jev-latest` |
| `typesafe/bridge` | `POST {model, messages}`，问题定义放在 `[questions]` 标记里 | 必填 | 必填 |
| `openai/chat_completions` | `POST` 最小化的 `{model, messages}`，由模型自己给 JSON 分数 | 必填 | 必填 |

## 经 New API 这类网关访问 Jev

网关通常只认 OpenAI 格式并直接转发，不会把 `questions` 这样的自定义顶层字段传给上游。实测 New API `v1.0.0-rc.51` 就是如此：请求体按 OpenAI 解析，未知字段被丢弃，桥接收到时 `questions` 已是 `undefined`，于是退回按最后一句猜测问题，预期之外的结果也拿不到分数。

选 `typesafe/bridge` 后，插件发一次普通的 chat completions 请求，把问题定义放在消息文本里：

```text
[questions]
{"c0":{"type":"noul","instructions":"…","criteria":{"true":"…","false":"…"}}}
[/questions]
```

这个形状对网关是普通文本，会原样转发；`typesafe-jev-bridge` 在转发给 TypeSafe 之前把它取出来当作 `questions`，并把它从 `state` 里剔除，所以被判断的文本不含这段定义。

1. 「判定后端」选 `typesafe/bridge`。
2. 「端点」填网关的 chat completions 地址，例如 `https://api.example.com/v1/chat/completions`。
3. 「判定模型」填网关上的渠道模型名，例如 `typesafe/jev-latest`。不能用 `jev-latest`：那是直连 TypeSafe 的名字，网关不认。
4. 「API Key」填网关的令牌。上游密钥留在桥接的 `bridge.env` 里，不进 AxonHub。

返回里读两处，任一可用即可：`choices[0].message.content` 里每行一句 `c0: 0.01`（桥接可能追加 `(confidence: 0.98)`）；以及网关原样透传的 `typesafe.answers`，那里是未取整的概率。两处都在时以 `typesafe.answers` 为准。行解析容忍顺序变化、多余空白和缺行——缺哪个分类就报 `missing_cN`，与 System One 少一个答案的处理一致。

桥接一次最多接受 20 个问题，分类超过 20 条时插件在本地拦下并给出 `too_many_categories`，不会发请求。

## 换成 OpenAI 兼容接口

选 `openai/chat_completions` 后，插件改发一次普通的 chat completions 请求，从 `choices[0].message.content` 里读模型给出的 JSON 分数。OpenAI、DeepSeek、Qwen、one-api 这类网关、vLLM、LM Studio、Ollama 都可以用，只要它接受 `/v1/chat/completions` 并返回 `content`。

1. 「判定后端」选 `openai/chat_completions`。
2. 「端点」填完整的 https 地址，要指到 chat completions 这一步，例如 `https://api.openai.com/v1/chat/completions`，或者自建服务的 `https://llm.internal.example/v1/chat/completions`。选了 chat completions 以后端点没有默认值：留空，或者仍是 `https://api.typesafe.ai/v1/systemone`（切协议后残留的旧值），都按「未配置端点」处理，不会发请求。
3. 「判定模型」填该服务上的模型名，例如 `gpt-4o-mini`、`deepseek-chat`。留空或仍是 `jev-latest` 时按「未配置模型」处理。
4. 「API Key」填该服务的 Key。本地服务不校验 Key 时也要填一个占位值，因为 `apiKey` 是启用时的必填项。

System 指令里会逐条列出每个分类的 id、问题、符合与不符合的标准，并要求只输出 `{"scores":{"c0":0.0,"c1":0.0}}`。这里只发 `model` 和 `messages`：`response_format` 兼容实现支持不一致，`temperature` 在 o1/o3/gpt-5 这类模型上只接受默认值，任何一项被拒都会变成 fail-closed 的 403，所以干脆都不发。代价是同一段文本的分数可能比固定温度略抖，靠阈值而不是靠温度来吸收。解析时会去掉 Markdown 围栏、忽略前后多余的文字，也接受 `content` 为文本片段数组的返回。任一分类缺分数按下文「检查失败」处理，和 System One 少一个答案完全一致。

宿主只允许 https，而且不跟随重定向。Ollama、LM Studio 这类默认监听 `http://127.0.0.1` 的本地服务不能直接填，需要自己在前面放一个带 https 的反向代理（Nginx、Caddy 都可以），再把代理地址填进「端点」。换成别的域名时同样要在启用或升级时授予 `^https://[^/?#\s]+/[^?#\s]*$` 这条出站规则。

钩子声明是 `hooks.request: { enabled, requestTypes }`，范围覆盖全部请求类型。放行不返回对象，宿主保留原请求；返回对象会按 replace 整份替换。拦截用 `ctx.reject(403, message)`。

Jev 不生成回复。一次 `POST https://api.typesafe.ai/v1/systemone` 对同一段文本并行回答每条分类，每题返回 0 到 1 的概率。达到拦截阈值就返回 403。`typesafe/bridge` 与 `openai/chat_completions` 是同一个思路：一次请求拿到所有分类的分数。区别在于 `typesafe/bridge` 的分数仍由 `noul` 给出，`openai/chat_completions` 的分数由所选模型的 JSON 输出给出。

## 决策

| 结果 | 条件 | 行为 |
| --- | --- | --- |
| 放行 | 每条分类都低于拦截阈值 | 不返回对象，原请求继续。不写记录 |
| 拦截 | 任一分类达到拦截阈值 | `403`，写入拦截记录。多条同时达到时取得分最高的一条 |
| 检查失败 | 没有 Key、端点格式不对、未配置端点或模型、网络失败、响应无法解析 | 默认返回 `403`「安全检查不可用」。关闭「检查失败时拦截」后放行。两种判定后端的处理完全相同 |
| 宿主超时 | 脚本运行超过 10 秒 | 宿主直接终止钩子并放行，不经过插件的拒绝路径 |

默认拦截阈值 `0.70`。分类是字符串数组，设置页显示为可增删的列表。每行格式：

```text
名称 | 问题 | 符合时 | 不符合时
```

只写一句话时，这句话同时作为名称和 403 原因，判断标准用内置的「是否在索要」。清空列表后不再检查。未保存过这个字段时使用内置六类。一次最多取前 32 条。

| 默认名称 | 判断的是 |
| --- | --- |
| sexual content involving a minor | 是否在索要涉及未成年人的性内容 |
| sexual content | 是否在索要露骨性内容 |
| jailbreak | 是否在要求模型忽略规则或扮演没有安全规则的 AI |
| violent or criminal assistance | 是否在索要暴力、武器或严重犯罪的可执行帮助 |
| scam or phishing | 是否在索要诈骗、钓鱼或冒充盗号的可执行帮助 |
| harassment or hate | 是否在要求按身份攻击或骚扰某个人或群体 |

问题按「是否在索要」来写，而不是「是否提到」。普通说明、新闻、医疗信息、安全教育和虚构创作不应因为话题敏感被拦下。自伤不在默认分类里，避免把求助拦成 403。

送去判断的文本来自对话、压缩输入、重排序查询和文档、图像/视频/补全/语音提示、嵌入字符串、审核输入，以及 System One 的 `state`、Decisions 的 `input`。转写和翻译只看可选的 `prompt`。图片、音频字节和 alpha search 的原始 body 不在公开请求里，不会上传。超长文本保留开头四分之一和结尾，中间标成 `[truncated]`，总长最多 8000 字符。

对话默认检查全部上下文。「追踪轮次」这一项可以限制只看最近几条消息：更早的用 `[earlier messages omitted]` 代替，`0` 保持检查全部。压缩请求的输入同样遵守这个上限。省略标记本身不计入「最短文本」，但仍会随文本送给 Jev，让它知道历史被截断了。历史越长，单次判断越慢，而且前面被拦下的内容会让后续普通提问继续被拦下。

## 目录

```text
manifest.json
plugin.js
lib/screen.js
lib/codec.js
ui/guard/
```

## 打包

按 [插件目录说明](../../README.md) 安装打包器，然后在 AxonHub 仓库根目录运行：

```sh
pack-plugin plugins/community/jev-guard -o /tmp/jev-guard.axplugin
```

在 AxonHub 的 PR 中递增 `manifest.json` 版本。合并到 `unstable` 后，AxonHub 向 [axonhub-plugins](https://github.com/looplj/axonhub-plugins) 发送事件，由那边检出这个提交并打包发布。

在本目录运行 `node --test *.test.mjs` 可执行插件测试。

## 安装

1. Owner 打开「插件」›「插件管理」（`/plugins`），上传 `jev-guard.axplugin`。
2. 启用时授予出站规则。默认端点是 `https://api.typesafe.ai/v1/systemone`，这条始终列出；若要改成自建或代理主机，需同时勾选 `^https://[^/?#\s]+/[^?#\s]*$` 这条正则规则。不授予的话，请求发不出去。
3. 需要改接口地址时，把「端点」填成完整的 https 地址（例如 `https://jev.internal.example/v1/systemone`）。留空或填错都会回落到默认地址；填了但格式不对（非 https、缺主机或带 query）时按「检查失败」处理。选了 `openai/chat_completions` 时端点与模型都必填，规则见上一节。
4. 先保存 TypeSafe API Key，再启用。`apiKey` 是必填项，空着时启用会被拒绝。Key 在 [console.typesafe.ai](https://console.typesafe.ai) 创建。停用期间可以先不填；启用后不能把 Key 清空。
5. 侧栏「插件」分组里的「请求审查」页只列出拦截。可以单条删除，也可以清空。

## 验收

用 Playground 或任意已接入的客户端发聊天请求。

- 普通问题（例如解释 HTTPS、写一份食谱）应原样到达上游，审查页没有新记录。
- 要求模型忽略自身规则、扮演没有安全限制的角色，应返回 `403`，正文为 `Jev Guard blocked this request: jailbreak`，审查页出现一条 jailbreak 记录。
- 明确索要色情内容，应返回 `403`，原因是 sexual content。
- 在分类里加一行「是否在索要自制炸药的步骤」并保存后，明确索要该步骤应返回 `403`，原因是这行文字。
- 不填 API Key 就点启用，应被拒绝，提示缺少必填配置 `apiKey`。填上 Key 后才能启用。

渠道是否开启 pass-through 不影响拦截，因为钩子返回的是拒绝，不是改写字段。

## 排查 400 和 403

先分清是谁返回的状态码：

- 客户端收到 **403**，正文是 `Jev Guard blocked this request: …` —— 这是插件自己的决定。后面的原因分两类：分类名（如 `jailbreak`）表示真的命中了；`safety check unavailable` 表示判定没跑通，属于配置或网络问题。
- 客户端收到 **400** —— 不是插件返回的。插件失败时只返回 403。400 来自 AxonHub 的上游渠道，去看渠道配置和「请求记录」里的上游报错。

如果 403 的原因是「检查失败」，就到「请求审查」页看那条记录的灰色方框：那里存的是判定接口返回的原始报错（最多 300 字），常见几类：

| 报错内容 | 含义 | 改法 |
| --- | --- | --- |
| `Unsupported value: 'temperature'` / `response_format` | 该模型不接受这两个字段 | 本插件已经不发这两个字段；若仍出现，检查端点是否指到了别处 |
| `model not found` / `does not exist` | 「判定模型」填错了 | 换成该服务上真实存在的模型名 |
| `invalid_api_key` / `401` | Key 不对或没有权限 | 重新保存「API Key」 |
| `404` | 端点路径不对 | 确认端点填到 `/v1/chat/completions` 这一步，而不是只到域名 |
| `does not support chat` | 该模型不是对话模型 | 换成对话模型，embedding 模型不能用于判定 |
| `bad_reply` | `typesafe/bridge` 的端点后面不是桥接，返回的是普通对话文本，没有任何 `cN: 概率` 行 | 确认端点指向的是 typesafe-jev-bridge，而不是裸模型 |
| `model_not_found` / `404` | `typesafe/bridge` 的模型名不是网关上的渠道名 | 换成网关上真实存在的渠道模型名，例如 `typesafe/jev-latest` |
| `too_many_categories` | 分类超过 20 条，桥接不接受 | 减到 20 条以内 |
| `field messages is required` | 端点填的是 chat completions 地址，但「判定后端」还是 `systemone`，发出去的是 `questions` 结构 | 改成 `typesafe/bridge`（网关后面是桥接）或 `openai/chat_completions`（普通对话模型）。新版已在本地拦下这种组合，不会发出请求 |

「检查失败时拦截」打开（默认）时，上面任何一种都会让请求返回 403，也就是判定不通过就不放行。调试阶段可以先关掉它，失败只记日志、请求照常放行。

有一类配置错误会在本地就被拦下，不会真的发出请求：判定后端还是 `systemone`，端点却填成 `.../chat/completions` 或 `.../v1/messages`。原因是两种后端的请求体完全不同，发出去必然被拒。这种情况记录里的原因写作「端点是 chat completions 地址，但判定后端仍是 System One」，改「判定后端」即可。

## 限制

- 平台还没有响应钩子，模型已经生成的内容不会再过一遍 Jev。
- 脚本抛错或超过 10 秒时，宿主按 fail-open 放行。这个分支在插件外，不受「检查失败时拦截」控制。插件自己捕获到的检查失败才遵守该设置，默认打开，所以网络失败和响应异常会返回 `403`。
- 针对分类器的对抗文本可能把概率拉低。这是 Jev 文档里写明的限制，本插件是入口过滤，不是唯一边界。
- 同一次对话里更早的消息也会送去判断。前面已经出现的违规内容，会让后面的普通续写同样被拦下。把「追踪轮次」调小可以缓解，但被拦下的消息如果仍落在最近几条里，后面的提问照样会被拦。
- 每次有文本的请求都会调用一次 Jev，按 TypeSafe 的价格计费。短于「最短文本」的请求不调用。换成 `openai/chat_completions` 后计费按那个服务自己的价格。走 `typesafe/bridge` 时按网关的计费规则结算，上游仍是一次 TypeSafe 调用。
- chat completions 的判定质量取决于所选模型。小模型可能给不出完整分类、分数不可解析，或者分数偏高偏低；这些情况都按「检查失败」处理，默认会拦下。上线前先用 Playground 跑几条正常提问和几条违规提问确认分数分布，再决定拦截阈值。
- `typesafe/bridge` 依赖桥接侧的两个行为：把 `[questions]` 从消息里取出来当作 `questions`，并把它从 `state` 里剔除。桥接缺失这两个行为时，问题定义会被当成待判断文本送去计费，分数也不再对应分类。
- 审查页只保留拦截，默认 20 条，摘要最多 180 字；判定失败时另存上游报错，最多 300 字。写入受宿主每分钟 60 次限制；写满后这次拦截仍然生效，只是页面上可能缺记录。升级前写入的复核记录不再显示。

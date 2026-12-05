# 启动恢复与覆盖模板迁移

服务端与 desktop 共用业务模块中的同一个启动恢复 hook。恢复完成后才启动 HTTP 监听。数据库恢复错误会从 FX 生命周期返回并使启动失败；排查启动错误、修复数据库问题后再重试。没有第二个异步 sweep。

## 选择恢复策略

默认配置是 `request_recovery.mode: conservative`，保留上游策略：只取消创建时间超过一小时的 `processing` 请求与执行记录。新鲜 processing、所有 pending 及终态记录均保持原状。共享数据库或拓扑未经核实时使用该默认值。时间阈值只是保守判断，并非分布式归属保证：实际运行超过一小时的请求仍可能被取消。

数据库仅由一个 AxonHub 进程使用时，可以显式设置：

```yaml
request_recovery:
  mode: single_instance_immediate
```

启用此模式表示操作者确认旧进程已停止，并且没有其他 server 或 desktop 进程使用该数据库。启用前必须核实这两个条件。启动时，同一事务会将所有 pending 和 processing 请求及执行记录转为 `failed`；执行记录显示 `interrupted by server restart`。已有终态和持久化正文不变，请求列表和详情可以离开实时 processing 状态。旧进程丢失的内存流内容无法重建。任一表更新失败时事务回滚，启动返回错误。

服务端也可使用环境变量 `AXONHUB_REQUEST_RECOVERY_MODE=single_instance_immediate`。Desktop 会主动清除 `AXONHUB_*` 环境变量，因此必须修改其选中的 YAML 配置文件；desktop 设置编辑保留其他配置键。恢复配置仅用于启动，重载配置不会再次恢复，也不会改变当前进程的恢复行为。无效模式名称会使配置加载失败。省略配置或使用空模式均采用保守策略；不会从 SQLite/PostgreSQL 类型或连接字符串推断单实例拓扑。

要停止使用即时恢复，为下次启动选择 `conservative`。它不能撤销已经提交的终态变更。多实例即时恢复需要请求归属或租约协议，不属于该选项。

## 模板函数约定

覆盖模板引擎中的参数顺序固定如下：

| 函数 | 参数约定 | 示例 |
| --- | --- | --- |
| `contains` | 子串、待匹配值 | `{{contains "claude" .Model}}` 或 `{{.Model | contains "claude"}}` |
| `regexMatch` | 正则、待匹配值 | `{{.Model | regexMatch "^claude-"}}` |
| `globMatch` | 模式、待匹配值 | `{{.Model | globMatch "claude-*"}}` |
| `lower` | 待转换值 | `{{.Model | lower}}` |
| `match` | 待匹配值、正则 | `{{match .Model "^claude-"}}` |
| `containsValue` | 待匹配值、子串；显式旧模板迁移目标 | `{{containsValue .Model "claude"}}` |

`contains` 始终使用上游 substring-first 约定，不会根据两个字符串自动猜测方向。`containsValue` 用不同名称保留旧 value-first 能力。JSON 操作数组、旧覆盖 map、condition 和 value 字段均保持现有存储格式，只修改经过确认的函数标识符；不要反转任意字符串参数或重写整份覆盖对象。

## 本地只读审计与预览

`axonhub template-audit` 不加载服务配置、不连接数据库、不启动服务。它只读取当前工作区内显式指定的一份 JSON 清单，并检查符号链接的最终目标仍在工作区内；不会搜索配置、读取生产数据库或写回模板。在工作区根目录使用包含该命令的已编译程序：

```text
axonhub template-audit --input .mcode-flow/local-template-inventory.json
axonhub template-audit --input .mcode-flow/local-template-inventory.json --preview
```

首先获得对确切配置或导出来源的授权，再将有关 condition/value 模板提取到已忽略的本地私有清单。不要把令牌或生产正文复制进仓库文件。自行私下保留清单索引与原始字段的映射。输入格式如下，示例为合成数据：

```json
[
  {
    "template": "{{contains (lower .Model) (index .Metadata \"needle\")}}",
    "syntax": "legacy-value-first",
    "inputs": [
      {"model": "CLAUDE-sonnet", "metadata": {"needle": "claude"}},
      {"model": "gpt-4", "metadata": {"needle": "claude"}}
    ]
  },
  {
    "template": "{{.Model | contains \"claude\"}}",
    "syntax": "upstream",
    "inputs": [{"model": "claude-sonnet"}]
  }
]
```

`syntax` 表示每一整个模板的来源判断，不是根据参数猜测：`legacy-value-first` 声明其中所有 `contains` 都按旧约定编写，`upstream` 声明均按现约定编写。来源未知时不填。混用两种约定的模板必须人工逐处核对，不能直接指定一种 syntax；人工确认后，可用明确的 `containsValue` 与上游 `contains` 共存。

命令使用 Go 模板的实际 parser/AST，定位字面量、pipeline、动态表达式、分支和命名模板中的直接 `contains` 调用。已声明旧语义的条目只将函数名替换为 `containsValue`，保留空白、注释、字符串和参数顺序。可选 `inputs` 用同一批输入对比声明语义下的旧模板与当前语义下的提案；结果不同或渲染报错会阻止该条提案。应提供来自已授权部署场景的正例、反例和边界输入。`checked_inputs: 0` 仅代表静态预览，没有行为验证证据。

默认输出只包含清单索引、状态、调用数、已比较输入数和例外代码。`--preview` 会另外把提案模板正文输出到 stdout；仅供本地私下核对，不要放进公开日志。两种模式都不会写回来源。存在例外时仍输出结构化报告，同时以非零码退出。来源/方向未知、解析错误、旧语义或未知语义下的间接函数 `call` 均进入明确例外，不输出部分迁移提案；需要人工处理后再应用。

核对预览、使用相同输入比较结果，并另行获得对真实来源写入和部署恢复配置选择的授权。该工具不会执行这些写入，也不能证明真实部署已经迁移。

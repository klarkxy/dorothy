**艾薇娜**

[https://github.com/klarkxy/dorothy/issues/113](https://github.com/klarkxy/dorothy/issues/113) 我感觉我们得讨论一下这个？

---

**Codex**

我觉得确实值得讨论。而且我看完了 [#113](https://github.com/klarkxy/dorothy/issues/113)、Gemini 的评审，以及最新 `main` 上的实现和设计文档之后，**我不太赞同 Gemini 推荐的选项 A。**

它对现有代码的分析基本正确，但我认为它低估了这篇文章对 Dorothy 的架构价值。

## 一、MiniMax 和 Dorothy 在解决两个层次的问题

MiniMax 的 PTC 主要解决的是：

> 模型已经决定要做一件事情，怎样让它以更少的推理、更少的上下文、更低的成本完成？

而 Dorothy 的 Reflex 还要解决一个更进一步的问题：

> 模型已经想明白了一件事情应该怎么做，下一次遇到同样的事情，还需要重新思考吗？

这两者其实有非常大的交集。

甚至我觉得，**PTC 可以成为 Dorothy 的模型思考向反射沉淀的中间形态。**

## 二、我们现有的设计其实已经走了一半

我查了最新代码，#110、#112、#116 都已经合入了。

| 能力 | MiniMax Code | Dorothy 现状 |
|---|---|---|
| 多工具组合 | JavaScript 程序 | 声明式反射计划 |
| 并行读取、串行写入 | 支持 | 已实现 |
| 中间结果不进入上下文 | 支持 | 已实现 |
| 条件过滤、遍历、聚合 | JS 原生能力 | 有限的声明式支持 |
| 跨轮中间状态 | store/load | 缺少通用机制 |
| 程序复用 | 保存 `.mjs` | 持久反射 |
| 脱离模型自主执行 | 不是文章重点 | 核心设计目标 |
| 事件触发与持续等待 | 不是文章重点 | Life Loop 已支持 |
| 分叉与上下文接力 | 支持部分状态恢复 | Segment DAG |

而且我们在 [D137 设计决策](https://github.com/klarkxy/dorothy/blob/main/plan/p2-app-runtime/README.md#L174) 中已经明确规定，Core 不引入任意脚本运行时。

这个决定我目前仍然认为是合理的，但它值得重新审视。

## 三、我真正感兴趣的是这个场景

假设你对 Dorothy 说：

> 帮我看看最近一周所有仓库的 PR，把 CI 失败的找出来，排除那些已经有后续提交修好的，按失败原因分类。

理想情况下，Dorothy 只需要思考一次执行方案。

接下来由程序完成：

- 获取仓库列表。
- 并行获取 PR。
- 查询 CI 状态。
- 过滤已经修复的失败。
- 收集必要的日志。
- 聚合结果。

最后把需要语义判断的部分交给模型。

然后你说：

> 以后每天早上都帮我看一下。

这时候，前面已经形成的执行逻辑，应该能够直接成为持久反射的一部分。

再然后你说：

> 今天第三个失败是怎么回事？

这时候，她应该能够直接取出刚才收集的中间结果，继续分析，无须重新跑一遍所有查询。

这里就同时涉及了 PTC、反射、跨轮状态、权限继承和任务生命周期。

## 四、我认为 #113 应该重新拆解成四个设计议题

按我认为的重要性排序：

1. **临时反射的表达能力**。现有声明式计划能否承载足够复杂的模型自主编排？是否需要引入某种受限编程能力？
2. **跨轮工作状态**。是否应该在长期记忆、会话历史之外，提供随任务和分支生命周期存在的临时数据空间？
3. **能力发现与工具组织**。即便 ACP 底座控制最终的模型请求，Dorothy 仍然可以决定自己对外暴露的能力如何组织、发现和组合。
4. **执行与展示优化**。包括独立输出预算、截图去重、审批等待、结构化截断等。

Gemini 推荐优先处理第四项。我反而认为前三项才是这篇文章最值得我们花时间讨论的地方。

---

## 我想先和你讨论第一个问题

**我们是否应该允许 Dorothy 自己编写程序，作为临时反射的执行逻辑？**

目前我能看到三条路线：

| 路线 | 做法 | 主要代价 |
|---|---|---|
| A．继续声明式 | 扩展现有 JSON 反射计划 | 容易逐渐造出一门难用的编程语言 |
| B．引入脚本沙箱 | 允许模型编写受限 JS，通过宿主调用能力 | 需要维护运行时、隔离、资源限制和权限边界 |
| C．双层执行 | 临时复杂编排允许使用沙箱，持久反射保持声明式 | 两种表达方式之间需要建立转换和验证机制 |

我目前比较倾向于 **C**，但还有一个顾虑。

如果我们希望 Dorothy 能够把自己想明白的事情逐渐变成反射，那么临时执行与持久执行之间的表达能力差距过大，会直接妨碍这种成长。

这也让我开始怀疑，当初 D137 里拒绝脚本运行时的决定，是否限制得过早了。

**你当初设想的反射，最终是希望它能够容纳模型自己写出来的程序，还是希望它始终是一套由 Core 完全理解、可以逐步检查的结构化动作？**

---

**艾薇娜**

我感觉我设想中的反射，其实就是靠PTC实现的。也就是run_code，但是一段带参数的固定脚本

---

**Codex**

那我理解了。这样一来，我们可能需要重新理解整个 Reflex 的设计。

**反射的本体就是一段参数化的、可以重复执行的程序。PTC 是它的执行机制。**

模型第一次遇到问题时，通过思考编写程序，调用 `run_code` 执行。等到这段程序被证明有效，就可以把它保存下来，成为反射。

例如：

```javascript
async function checkPR({ repo, pr, reviewer }) {
  const comments = await github.getReviews(repo, pr)
  const head = await github.getHead(repo, pr)
  const lastSeen = load("last_seen")

  const pending = comments.filter(c =>
    c.author === reviewer &&
    c.commit === head &&
    c.id !== lastSeen
  )

  if (pending.length === 0) return

  await think({
    question: "这些审查意见是否需要处理？",
    context: pending
  })

  store("last_seen", pending.at(-1).id)
}
```

这段程序可以有完全不同的使用方式。

| 使用方式 | 行为 |
|---|---|
| 普通 PTC | 模型当场编写，执行一次 |
| 临时反射 | 保存脚本，绑定当前 PR，定期执行，PR 关闭后结束 |
| 持久反射 | 保存脚本，订阅新 PR 事件，动态传入参数 |
| 主动调用 | 模型发现已有脚本，直接传参复用 |

它们共享同一份程序、同一个运行时、同一套工具和权限检查。

区别在于参数、触发条件、授权范围和生命周期。

## 这甚至可以统一 Life Loop 和 Agent Loop

```text
                  Life Loop
                      │
                    事件
                      │
                  匹配反射
                      │
                 run_code
                      │
            ┌─────────┴─────────┐
            │                   │
        已知处理逻辑         需要新的判断
            │                   │
         直接执行             think()
            │                   │
            │               Agent Loop
            │                   │
            │           思考、调用工具、编写程序
            │                   │
            │              形成新的反射
            │                   │
            └─────────┬─────────┘
                      │
                  Life Loop
```

这里最有意思的是 `think()`。

**思考本身也可以成为反射程序能够调用的一项能力。**

反射执行到某个地方，发现需要智能判断，就唤醒模型。判断完成以后，程序可以根据结果继续执行。

这和我们之前讨论的「什么时候需要重新开始思考」完全吻合。

## 那么 D137 就确实需要重新考虑了

按照这个理解，我会撤回上一条回复中对双层执行方案的倾向。

我们没有必要让模型先用 JavaScript 解决问题，再把它翻译成另一套 JSON 声明式语言才能保存为反射。这个翻译过程本身就可能丢失能力，引入错误，还要消耗额外的推理。

更自然的方式是让同一段程序从一次性执行逐渐获得复用、触发和持续运行的能力。长期执行的授权仍然单独管理。

---

不过，这里有一个我认为非常关键的设计问题，想先和你确认。

**在你的设想中，反射脚本是否允许调用大模型，并取得大模型的返回值，继续执行后面的程序？**

例如：

```javascript
const result = await think({
  question: "这个问题是否值得修复？",
  context: issue,
  schema: {
    shouldFix: "boolean",
    reason: "string"
  }
})

if (result.shouldFix) {
  await createTask(issue, result.reason)
}
```

如果允许，那么反射本身就具备了编排智能行为的能力，模型可以作为程序中的一个函数被调用。

我个人非常倾向于允许。这会让 Dorothy 的整个架构变得相当有意思。

---

**艾薇娜**

方案刚才我在margo那边讨论了一些，但是我们这边是通用person agent，可能略有不同

---

**Codex**

我看了你刚才在 Margo 那边的完整讨论，以及已经拆好的 [#321 goja PTC 总体设计](https://github.com/klarkxy/margo/issues/321) 和下面九个子任务。

我认为技术选型可以高度一致，但 Dorothy 的 PTC 在整个产品中的地位会有很大的不同。

**Margo 的 PTC 是模型使用工具的一种方式，而 Dorothy 的 PTC 有可能成为整个 Agent 的行为执行机制。**

## 一、哪些设计可以直接沿用

Margo 那边已经讨论清楚的技术问题，我认为不用重复讨论。

| 设计 | Dorothy 的选择建议 |
|---|---|
| JavaScript 引擎 | goja |
| 运行环境 | 独立 Worker 子进程 |
| 分发 | 同一可执行文件，通过内部子命令启动 |
| 宿主通信 | 受限 IPC |
| 运行时生命周期 | 每次执行创建全新 Runtime |
| 并行调度 | Go 宿主负责 |
| 数据交换 | 结构化输入输出 |
| 跨轮状态 | 宿主管理 `store/load` |
| 资源限制 | 宿主与操作系统共同约束 |
| 权限检查 | 每次工具调用独立核验 |

甚至将来两个项目可以考虑共用一个底层 Go 库，处理 goja Worker、通信、资源控制和工具注册。业务能力各自实现。

## 二、真正不同的地方

| 维度 | Margo | Dorothy |
|---|---|---|
| 目标 | 完成一次代码审查 | 长期陪伴和协助主人 |
| 工具范围 | 相对固定的审查工具 | 动态增长的个人能力 |
| 副作用 | PTC 首版只读 | 需要读写、操作和交互 |
| 脚本来源 | 模型临时生成 | 模型生成、保存、修改、复用 |
| 生命周期 | 一次审查 | 几毫秒到数年 |
| 触发来源 | 模型主动调用 | 模型、主人、时间、事件、其他反射 |
| 状态归属 | 审查任务与 Agent 分支 | 会话、任务、反射实例等 |
| 模型依赖 | 模型发起执行 | 可以完全脱离模型执行 |
| 执行中断 | 失败后重新调查 | 需要等待、恢复、取消和核对副作用 |

其中有三个问题，我觉得是 Dorothy 必须单独设计的。

## 三、反射应该是一等公民

在 Margo 里，模型可以这样调用：

```javascript
run_code({
  code: "...",
  inputs: {}
})
```

在 Dorothy 里，我希望同一段代码还可以被保存为一个有名字、有参数定义、有版本的函数。

例如：

```javascript
function checkWeather({ city, threshold }) {
  const weather = tools.weather.forecast({ city })

  if (weather.rainProbability >= threshold) {
    tools.notify({
      text: `今天${city}可能下雨，记得带伞。`
    })
  }
}
```

随后 Dorothy 可以：

- 现在执行一次。
- 明天早上执行一次。
- 每天早上执行。
- 在主人准备出门时执行。
- 被另一段反射调用。
- 主人在对话中要求修改降雨概率阈值。

这些场景共用一份脚本。

我会把它拆成四个相对独立的概念。

| 概念 | 负责什么 |
|---|---|
| Script | 怎么做，包含代码、参数定义和版本 |
| Trigger | 什么时候做 |
| Grant | 允许做什么、针对谁做、有效期多久 |
| State | 上一次执行到哪里，记住了什么 |

**反射就是这四者的组合。**

这样也保留了我们之前在《事件与 Reflex》中强调的原则。学会一件事，并不自动获得以后执行这件事的授权。

## 四、Dorothy 的工具集应该可以成长

Margo 的工具基本是开发者提前定义好的。

Dorothy 未必如此。

假设 Dorothy 今天学会了如何查询某个网站上的快递物流，明天学会了如何整理账单，后天学会了如何操作家里的智能设备。

如果这些能力都能保存为参数化脚本，那么它们本身也可以成为其他脚本能够调用的工具。

```javascript
const deliveries = reflex.trackPackages()
const schedule = reflex.getTodaySchedule()
const weather = reflex.checkWeather()

tools.notify({
  text: formatMorningReport(
    deliveries,
    schedule,
    weather
  )
})
```

这意味着 Dorothy 的能力可以逐渐组合和积累。

```text
原生能力
  ├── 文件
  ├── 浏览器
  ├── MCP
  ├── 记忆
  └── 通知
        │
        ▼
基础反射
  ├── 查询快递
  ├── 查询天气
  └── 整理日程
        │
        ▼
组合反射
  ├── 每日晨报
  ├── 出门前提醒
  └── 出差准备
```

这里也恰好解决了 #113 提到的长尾工具发现问题。

随着 Dorothy 学会的事情越来越多，模型可以按需搜索已有能力，读取参数定义，直接调用。无需每轮都把所有能力塞入上下文。

## 五、最需要重新设计的是等待机制

Margo 的脚本通常在很短时间内执行结束。

Dorothy 可能出现这种需求：

> 帮我盯着这个商品，降价到 3000 元以内就问我买不买，我同意以后再下单。

从脚本作者的角度，最自然的表达是类似这样的伪代码：

```javascript
const product = await waitUntil(
  () => tools.getProduct(inputs.url),
  item => item.price <= 3000
)

const approved = await askUser(
  `现在价格是 ${product.price} 元，要买吗？`
)

if (approved) {
  await tools.purchase(product.id)
}
```

但是这个程序可能要等三个月。

我们显然不能让一个 goja Worker 在内存里挂三个月，也不能因为电脑重启就丢失这个等待，更不能在恢复时重复下单。

这里就需要利用 Dorothy 已有的 Life Loop、等待票据、事件机制和执行回执。实际购买前还需要重新核对商品、价格和授权。

---

## 所以，我想先讨论一个最根本的区别

**你希望反射脚本本身具有跨时间等待的能力吗？**

这里有两种设计思路。

### 方案 A：每次反射都是短时间执行的函数

```javascript
function onPriceChanged(product) {
  if (product.price <= 3000) {
    tools.askUser(...)
  }
}

function onUserApproved(event) {
  tools.purchase(...)
}
```

等待和事件关联由 Life Loop 负责，脚本每次执行完就退出。

### 方案 B：反射可以是一段持续数月的程序

```javascript
const product = await waitForPrice(...)
const approved = await askUser(...)

if (approved) {
  await purchase(...)
}
```

底层由 Core 负责挂起、持久化和恢复，Worker 可以随时释放。实现上需要额外解决执行重放、状态恢复和副作用去重。

我个人更喜欢 B 的表达能力，也认为 A 与 Dorothy 现有的事件架构更加自然地契合。

这个选择会直接决定我们是在设计一个事件驱动的脚本系统，还是一个支持持久执行的 JavaScript 工作流运行时。后者的工程复杂度会明显高一个层级。

---

**艾薇娜**

咦，我突然想到，这不就是lua在做的事情么

---

**Codex**

对！而且你这一提醒，我觉得 **Lua 可能比 JavaScript 更符合 Dorothy 的设计初衷。**

我们刚才讨论了半天的东西，其实正是 Lua 当初被设计出来要解决的问题。

Lua 本身就是一门嵌入式扩展语言。宿主程序提供基础能力，Lua 负责组合这些能力、定义行为和响应事件。[Lua 官方手册](https://www.lua.org/manual/5.4/manual.html#1)

## 一、想想游戏引擎是怎么使用 Lua 的

| 游戏引擎 | Dorothy |
|---|---|
| 游戏引擎核心 | Core |
| 游戏主循环 | Life Loop |
| 游戏事件 | 主人消息、定时器、外部事件 |
| 引擎 API | Dorothy Actions |
| NPC 行为脚本 | Reflex |
| Lua Mod | 新增能力与反射 |
| 游戏存档 | 持久化状态 |
| NPC AI 决策 | Agent Loop |

甚至可以说，**Dorothy 是一个能够自己编写和修改行为脚本的 Agent。**

普通游戏需要开发者给 NPC 编写 Lua 脚本，而 Dorothy 可以在与主人相处的过程中自己编写。

## 二、Lua 写反射其实相当自然

假设我们设计一套这样的宿主 API。

### 每天早上的天气提醒

```lua
function run(params)
    local weather = tools.weather(params.city)

    if weather.rain_probability > 0.6 then
        notify("今天可能下雨，出门记得带伞。")
    end
end
```

### 监控 PR 审查

```lua
function run(params)
    local pr = github.get_pr(params.repo, params.number)

    if pr.closed then
        return finish()
    end

    local last = load("last_review")
    local reviews = github.reviews(pr)

    for _, review in ipairs(reviews) do
        if review.id > (last or 0) then
            think({
                question = "这条审查意见需要处理吗？",
                context = review
            })

            store("last_review", review.id)
        end
    end
end
```

### 组合已有反射

```lua
function run(params)
    local weather = reflex.weather()
    local schedule = reflex.today_schedule()
    local packages = reflex.track_packages()

    notify(reflex.morning_report(
        weather, schedule, packages
    ))
end
```

模型只需要学会 Dorothy 提供的 API，就可以使用现成的语言组织行为。

## 三、Lua 还有一个特别适合我们的特性：协程

刚才我们纠结的等待问题，Lua 原生就提供了 `coroutine.yield` 和 `coroutine.resume`。

我们可以把它们包装成：

```lua
function run(params)
    local product = wait_for_price(
        params.url,
        params.price
    )

    local approved = ask_user(
        "已经降价到 " .. product.price .. " 元，买吗？"
    )

    if approved then
        purchase(product)
    end
end
```

执行到 `ask_user()` 时，协程挂起，控制权交还给 Life Loop。主人回复后，Life Loop 恢复协程并传入回复。

脚本可以保持非常自然的顺序结构。[Lua 协程文档](https://www.lua.org/manual/5.4/manual.html#2.6)

当然，**原生 Lua 协程不能直接解决跨进程持久化。** `string.dump` 只能保存函数的二进制表示，无法直接保存完整的协程执行现场。重启恢复仍然需要 Core 设计检查点或重放机制。[Lua string.dump 文档](https://www.lua.org/manual/5.4/manual.html#pdf-string.dump)

## 四、Go 也有现成的 Lua 实现

比如 [GopherLua](https://github.com/yuin/gopher-lua)，纯 Go 实现的 Lua 虚拟机，支持宿主函数注册、协程和上下文取消。

这意味着我们仍然可以保留 Margo 那边讨论出来的独立 Worker 架构。

```text
Dorothy Core
│
├── Life Loop
├── Agent Loop
├── Memory
├── Segment DAG
├── Actions & Permissions
│
└── Reflex Runtime
    ├── Trigger
    ├── Scheduler
    ├── State
    └── Lua Worker
        ├── tools.*
        ├── reflex.*
        ├── store / load
        ├── think
        ├── notify
        └── wait
```

## 五、重新比较 Lua 和 JavaScript

| 维度 | Lua | JavaScript |
|---|---|---|
| 嵌入式扩展 | 原生设计目标 | goja 可以实现 |
| 模型编写熟练度 | 预计较好 | 预计更好 |
| 语言复杂度 | 较低 | 较高 |
| 协程式行为编排 | 原生支持 | 可用 Generator 等机制 |
| JSON 数据处理 | 需要宿主适配 | 更自然 |
| 跨进程持久化 | 需要额外设计 | 需要额外设计 |
| 纯 Go 实现 | GopherLua | goja |
| 与 Margo 共用运行时 | 较难 | 容易 |

我的初步倾向是：

- **Margo 使用 JavaScript**，侧重模型临时编写数据调查程序。
- **Dorothy 使用 Lua**，侧重长期保存、复用和组合行为脚本。

具体选型仍值得用真实模型生成脚本做一次对照实验。

---

不过，你这个想法让我意识到一个更重要的问题。

我们之前一直把 PTC 当作反射的一种实现方式来讨论。

如果采用 Lua，我们甚至可以考虑把 **Lua 定义为 Dorothy 的原生行为语言**。

模型负责学习、理解、判断和编写行为，Lua 负责执行已经学会的行为，Go 负责维持整个生命循环、提供能力和约束权限。

那么 Dorothy 的成长，就可以有一个非常具体的表现形式。

**她拥有的、经过验证的、能够独立运行的 Lua 函数越来越多。**

而且这些函数可以被她自己阅读、理解、修改、组合，甚至在获得授权后教给另一个 Dorothy 实例。

我觉得这个方向已经比单纯讨论怎么实现 PTC 更有意思了。

---

**艾薇娜**

那lua和js，你怎么考虑？lua已经很久没更新了

---

**Codex**

我重新查了一下，Lua 其实还在更新，只是发布节奏比较慢。

- **2025 年 12 月 22 日**，Lua 5.5 正式发布。
- **2026 年 8 月 3 日**，Lua 5.5.1 发布。
- **2026 年 8 月 25 日**，Lua 5.4.9 发布，5.4 系列结束维护。

来源：[Lua 官方版本历史](https://www.lua.org/versions.html)。

不过，重新权衡之后，**我现在更倾向于 Dorothy 也使用 JavaScript。大约是 JS 75%，Lua 25%。**

## 一、真正需要比较的是 Go 生态中的实现

| 维度 | GopherLua | Golua | goja |
|---|---|---|---|
| 语言 | Lua 5.1+ | Lua 5.5 | JavaScript |
| 纯 Go | ✅ | ✅ | ✅ |
| 近期维护 | 2026 年 4 月发布 | 已跟进 Lua 5.5 | 2026 年 12 月仍有更新 |
| 原生协程 | ✅ | ✅ | Generator 等机制 |
| 内置 CPU、内存配额 | 较弱 | ✅ | 较弱 |
| JSON 处理 | 需要适配 | 需要适配 | 原生支持 |
| 与 Margo 技术复用 | ❌ | ❌ | ✅ |

参考：[GopherLua](https://github.com/yuin/gopher-lua)、[Golua](https://github.com/arnodel/golua)、[goja](https://github.com/dop251/goja)、[goja 发布记录](https://pkg.go.dev/github.com/dop251/goja)。

值得注意的是，如果最终选择 Lua，我会优先评估 `arnodel/golua`，它提供的 CPU 和内存配额机制对于 Agent 执行生成脚本很有吸引力。

## 二、Dorothy 有一个传统 Lua 应用没有的特点

**编写脚本的主要是大模型。**

这是我改变倾向的主要原因。

游戏引擎选择 Lua 时，主要考虑嵌入成本、执行效率、语言复杂度和开发者体验。

而我们还要考虑：

- 模型一次生成正确脚本的概率。
- 模型排查和修复脚本的能力。
- 不同厂商、不同尺寸模型的兼容性。
- 模型能否正确组合复杂的数据处理逻辑。
- 为了教模型使用这门语言，需要额外提供多少上下文。

这些方面我预计 JavaScript 更占优势，虽然最终仍需通过实际评测验证。

尤其 Dorothy 可以更换 ACP 底座，未来也可能使用能力较弱的本地模型。

## 三、JavaScript 更贴近 Agent 的数据环境

Dorothy 的绝大部分数据天然就是 JSON。

- MCP 工具参数和返回值
- ACP 消息
- 浏览器数据
- REST API
- 结构化模型输出
- Deep View 数据
- 反射参数与状态

举个例子，筛选失败的任务，按照项目分组。

**JavaScript**

```javascript
const tasks = tools.tasks.list()

const failed = tasks
    .filter(t => t.status === "failed")
    .reduce((groups, task) => {
        const key = task.project || "unknown"
        groups[key] = (groups[key] || 0) + 1
        return groups
    }, {})

return failed
```

**Lua**

```lua
local tasks = tools.tasks.list()
local failed = {}

for _, task in ipairs(tasks) do
    if task.status == "failed" then
        local key = task.project or "unknown"
        failed[key] = (failed[key] or 0) + 1
    end
end

return failed
```

这个例子两者都很自然。

但随着结构化数据逐渐复杂，Lua 的 table 需要额外处理空数组与空对象的区分、`nil` 与 JSON `null` 的映射、从 1 开始的数组索引等问题。

这些都是宿主和模型需要共同遵守的额外约定。

## 四、Lua 最大的优势，实际上没能解决我们最困难的问题

之前让我倾向 Lua 的主要原因是协程。

但是仔细想想：

| 问题 | Lua 协程 | JavaScript |
|---|---|---|
| 暂停执行等待工具返回 | 能 | 能 |
| 等待主人回复 | 能 | 能 |
| 等待三个月后继续执行 | 需要宿主支持 | 需要宿主支持 |
| 电脑重启后恢复 | 需要宿主支持 | 需要宿主支持 |
| 脚本版本升级后恢复 | 需要宿主支持 | 需要宿主支持 |
| 避免重复付款或发送消息 | 需要宿主支持 | 需要宿主支持 |
| 权限撤销后阻止后续执行 | 需要宿主支持 | 需要宿主支持 |

真正困难的部分都落在 Core。

而如果我们最终采用事件驱动、短时间执行、显式保存状态的设计，Lua 的协程优势就更小了。

## 五、两个项目共用运行时的价值可能比想象中更大

如果 Margo 和 Dorothy 都选择 goja，我们就有机会维护一套独立的通用 PTC 执行库。

```text
                 通用 PTC Runtime
                 ├── goja
                 ├── Worker
                 ├── IPC
                 ├── 资源限制
                 ├── 工具注册
                 ├── 并发调度
                 ├── store/load
                 └── 输出管理
                       │
            ┌──────────┴──────────┐
            │                     │
          Margo                Dorothy
            │                     │
       代码调查工具             个人能力
       GitHub 工具             MCP 工具
       证据追踪                 浏览器
       审查上下文               反射系统
                               Life Loop
```

尤其是进程隔离、资源限制、异常回收、取消传播这些部分，维护两套实现的成本不低。

当然，目前两个项目都尚未完成这套运行时，可以先保持接口设计兼容，等实际需求稳定后再决定是否抽取公共库。

## 六、我的最终建议

**采用 Lua 的设计思想，使用 JavaScript 作为实现语言。**

具体来说：

- Go 负责整个 Agent 的生命周期和宿主能力。
- goja 负责执行模型编写的行为脚本。
- JS 只接触宿主显式提供的 API。
- 每次执行创建独立运行环境。
- 反射以版本化的 JS 源码保存。
- 状态由 Core 持有，避免依赖 JS 堆的生命周期。
- 事件、定时、等待和恢复统一由 Life Loop 管理。
- 一次性 PTC 和长期反射共用执行引擎。

不需要引入 Node.js，也不需要 npm，更不需要支持完整的浏览器运行环境。

实际上，我觉得你刚才提到 Lua，最有价值的地方是让我们意识到了 **Dorothy 需要一门嵌入式行为语言**。

至于这门语言是不是 Lua，倒没有那么重要。

---

**艾薇娜**

确实，很有道理。不过你还得设计脚本复用能力来着。第一阶段我们可以不考虑脚本之间的互相require，但是某种意义上很久以后会用上的

---

**Codex**

我觉得脚本复用应该从第一阶段就作为核心能力设计进去。即使暂时不支持 `require`，也应该提前确定脚本的身份、接口、版本和存储方式。

否则以后很容易出现大量散落在不同反射中的重复代码。

## 一、把 Script 从 Reflex 中独立出来

我想调整一下之前的设计。

**Script 是 Dorothy 学会的一种做事方法，Reflex 是 Dorothy 在什么情况下应该使用这种方法。**

例如：

```text
Script: 查询快递物流
    │
    ├── 主人问「我的快递到哪了」
    ├── 每天早上自动查询
    ├── 收到取件短信后查询
    └── 以后被每日晨报脚本调用
```

这四种场景可以引用同一份脚本。

整体关系可以设计为：

| 对象 | 职责 |
|---|---|
| Tool | 宿主提供的原子能力 |
| Script | 可复用的参数化程序 |
| Reflex | 触发条件、脚本引用、参数绑定、授权和生命周期 |
| Run | 一次具体的执行及其回执 |
| State | 某个执行实例或反射实例持有的状态 |

这样 Script 就具有独立存在的价值，即使没有任何反射引用它。

## 二、第一阶段就提供完整的脚本管理能力

模型可以直接使用以下接口，具体名称以后再统一。

```javascript
run_code({ code, inputs })

script.save({ name, description, code, inputSchema })

script.search({ query })

script.describe({ id })

script.read({ id, version })

script.run({ id, version, inputs })

script.update({ id, code, expectedVersion })

script.archive({ id })
```

例如 Dorothy 第一次帮你查询快递时，临时编写了一段程序。

经过执行验证后，她可以将其中有复用价值的部分保存下来。

```javascript
function main({ company, trackingNumber }) {
    const result = tools.logistics.query({
        company,
        trackingNumber
    })

    return {
        status: result.status,
        latest: result.events[0],
        delivered: result.status === "delivered"
    }
}
```

保存后的元数据类似：

```json
{
  "id": "scr_01JXYZ",
  "name": "logistics.track",
  "description": "查询指定快递单号的物流状态和最新进展",
  "version": 3,
  "language": "javascript",
  "runtime": "goja",
  "entry": "main",
  "inputSchema": {
    "type": "object",
    "properties": {
      "company": { "type": "string" },
      "trackingNumber": { "type": "string" }
    },
    "required": ["company", "trackingNumber"]
  },
  "capabilities": [
    "logistics.query"
  ],
  "dependencies": {}
}
```

下一次主人再问快递，她就可以搜索已有脚本并直接调用。

```javascript
script.run({
    id: "scr_01JXYZ",
    inputs: {
        company: "顺丰",
        trackingNumber: "SF123456789"
    }
})
```

## 三、脚本发现比脚本保存更加重要

假设 Dorothy 陪伴主人三年，积累了两千个脚本。

全部注入上下文显然不可行。这里正好可以借鉴 #113 中长尾工具的按需发现机制。

我建议分三个层次。

| 层次 | 模型获得的信息 |
|---|---|
| `script.search` | 名称、用途、匹配度、使用情况 |
| `script.describe` | 输入输出定义、权限需求、调用示例 |
| `script.read` | 完整源码、版本历史、依赖关系 |

正常复用只需要前两层。

只有准备修改、排查故障或者学习已有实现时，才需要阅读全文。

检索还可以结合 Dorothy 已有的记忆系统。例如：

> 主人所说的「查一下我的包裹」，过去通常使用 `logistics.track`，快递单号来自购物订单。

记忆负责帮助她想起应该使用什么，脚本负责实际执行。

## 四、版本管理必须从第一天开始

这是我认为最不能省略的部分。

假设已有三个反射引用同一个脚本：

```text
logistics.track
    ├── v1
    ├── v2 ← 每日晨报
    │       └── 到件提醒
    └── v3 ← 当前最新版
```

Dorothy 今天修改了查询逻辑，不能因此让明天早上运行的所有反射都发生未经验证的行为变化。

我建议：

- 脚本具有永久稳定的 ID，允许重命名。
- 每次修改产生不可变的新版本。
- 主动调用默认使用当前可用版本。
- 持久反射默认引用确定版本。
- 升级反射引用时支持试跑和回退。
- 新版本需要扩大权限时重新获得授权。
- 仍被引用的历史版本不能直接清除。

这样 Dorothy 可以放心地改进自己的能力。

## 五、为未来的 `require` 留好位置

第一阶段不需要实现模块加载器、依赖解析器或者包管理器。

但是可以提前约定几件事情。

### 1. 统一脚本接口

所有可复用脚本都采用明确的入口函数、参数和返回值。

```javascript
function main(inputs) {
    return result
}
```

避免依赖全局变量或上一次执行残留的环境。

### 2. 提前保留依赖声明

未来可能是这样的：

```json
{
  "name": "daily.morning_report",
  "version": 5,
  "dependencies": {
    "weather": {
      "id": "scr_weather",
      "version": 3
    },
    "logistics": {
      "id": "scr_logistics",
      "version": 7
    }
  }
}
```

然后脚本中可以：

```javascript
const weather = require("weather")
const logistics = require("logistics")

function main(inputs) {
    return {
        weather: weather({ city: inputs.city }),
        packages: logistics(inputs.package)
    }
}
```

这里的 `require` 只解析 Dorothy 自己管理的已声明脚本，不开放任意文件路径和 npm 包加载。

### 3. 权限不能随依赖自动继承

假设天气脚本拥有定位能力，晨报脚本引用它，也不能因此自动获得定位权限。

实际调用仍需经过宿主核验，整个调用链共享执行预算，并记录具体使用过的脚本版本。以后支持依赖时还需要处理循环引用和调用深度。

## 六、脚本和状态一定要分开

同一个商品监控脚本可以同时监控十个商品。

```text
Script: shopping.price_monitor
    │
    ├── Reflex A：显卡
    │     └── State：上次价格 4999
    │
    ├── Reflex B：显示器
    │     └── State：上次价格 2399
    │
    └── Reflex C：手机
          └── State：上次价格 3999
```

因此 `store/load` 默认应该绑定当前执行所属的反射实例或任务作用域。

脚本本身只保存逻辑。

这也为以后脚本之间互相调用、跨会话复用乃至跨设备同步创造了条件。

---

## 七、我觉得还有一个非常值得讨论的问题

**Dorothy 是否可以自主决定将自己临时编写的脚本保存为可复用脚本？**

我倾向于允许，而且不需要每次询问主人。

例如：

| 行为 | 我的建议 |
|---|---|
| 临时编写并运行脚本 | 在当前授权范围内自主完成 |
| 保存有复用价值的脚本 | 自主完成 |
| 修改已有脚本并生成新版本 | 自主完成 |
| 搜索、阅读已有脚本 | 自主完成 |
| 创建未来自动执行的反射 | 需要有效授权 |
| 扩大已有反射的权限范围 | 需要主人授权 |

我甚至觉得，这应该成为 Dorothy 自我成长的一部分。

她可以主动整理自己积累的脚本，发现重复实现，修复失效的接口，改进低效率的逻辑，逐渐形成一套属于她自己的函数库。

**记忆让她记得过去发生了什么，认知让她理解主人和世界，脚本让她保留已经学会的做事方法，反射让她知道什么时候应该行动。**

这四者放在一起，我觉得 Dorothy 的整体设计就更加完整了。

---

**艾薇娜**

诶，我在想，我们这个PTC是不是应该专门做个库，这样就不用维护两套了

---

**Codex**

我认为应该，而且**现在就是独立建库的好时机**。

我刚看了一下 Margo 那边的进度，[PR #332](https://github.com/klarkxy/margo/pull/332) 已经开始实现 goja PTC，但还没有合并。目前只实现了基础运行时，Worker、进程隔离、资源限制和持久化都还没开始接入。

现在抽出来的成本很低。

而且我觉得这个库完全可以作为一个独立的开源项目来定位。

## 一、这个库到底提供什么？

**一个面向 AI Agent 的、可嵌入 Go 应用的 JavaScript 程序化工具调用运行时。**

暂时叫 `ptc-go`。

```text
                   ptc-go
                      │
        ┌─────────────┼─────────────┐
        │             │             │
      Margo        Dorothy       其他 Agent
        │             │             │
    代码审查       通用个人助手      自定义用途
```

任何 Go 编写的 Agent，只要注册自己的工具，就可以获得 PTC 能力。

我也查了一下现有生态，已经有类似的项目：

- [codemode-go](https://pkg.go.dev/github.com/gtoxlili/codemode-go)，基于 goja 的进程内 JavaScript 工具编排。
- [mcpfold](https://pkg.go.dev/github.com/henomis/mcpfold)，将 MCP 工具转换为可通过 JavaScript 调用的接口，支持 goja 和 QuickJS。

我们的差异化可以放在独立 Worker、资源隔离、宿主调度、事务式中间状态和可复用脚本上。

## 二、哪些东西应该放进公共库？

| 能力 | ptc-go | Margo | Dorothy |
|---|:---:|:---:|:---:|
| goja 执行引擎 | ✅ | | |
| Worker 进程管理 | ✅ | | |
| IPC 通信 | ✅ | | |
| CPU、内存、超时限制 | ✅ | | |
| 工具注册与参数校验 | ✅ | | |
| 读写并发调度 | ✅ | | |
| 权限检查接口 | ✅ | | |
| 具体权限策略 | | ✅ | ✅ |
| `store/load` 事务机制 | ✅ | | |
| 状态实际存储与生命周期 | | ✅ | ✅ |
| 输出压缩与截断 | ✅ | | |
| 脚本执行与模块加载 | ✅ | | |
| 脚本搜索、版本管理 | | | ✅ |
| 代码调查与证据追踪 | | ✅ | |
| Reflex 与 Life Loop | | | ✅ |
| Segment DAG | | | ✅ |
| 模型选择与调用 | | ✅ | ✅ |

有一个很重要的原则：

**公共库不需要知道 Agent 是什么，甚至不需要知道 LLM 是什么。**

它只需要知道宿主提供了哪些能力、执行什么程序、有哪些限制，以及如何返回执行结果。

## 三、我设想的调用方式

以下是拟议 API。

### 宿主注册工具

```go
engine := ptc.New(ptc.Config{
    MaxConcurrency: 4,
    Timeout:        30 * time.Second,
    MemoryLimit:    64 << 20,
})

engine.Register("read_file", ptc.Tool{
    Description: "Read a file",
    Mode:        ptc.ReadOnly,
    Handler:     readFile,
})

engine.Register("write_file", ptc.Tool{
    Description: "Write a file",
    Mode:        ptc.Mutating,
    Handler:     writeFile,
})
```

### 执行模型生成的程序

```go
result, err := engine.Run(ctx, ptc.Request{
    Code: `
        const files = tools.list_files(inputs)

        const results = batch(
            files.map(path => ({
                tool: "read_file",
                args: { path }
            }))
        )

        emit(results.filter(r => r.ok))
    `,
    Inputs: inputs,
})
```

### 宿主接入自己的业务能力

```go
engine.SetAuthorizer(authorizer)
engine.SetStateStore(stateStore)
engine.SetObserver(observer)
engine.SetScriptResolver(resolver)
```

Margo 可以在这些接口上实现审查范围、证据记录和检查点。

Dorothy 可以实现主人授权、反射实例状态、脚本引用和分支隔离。

## 四、脚本复用也可以纳入公共库的设计

刚才我们讨论的 `require`，我认为就是一个非常适合放进公共库的能力。

公共库负责：

- 脚本入口和参数约定。
- 模块解析接口。
- 依赖加载。
- 循环依赖检查。
- 共享执行预算。
- 调用链追踪。

宿主负责：

- 脚本保存在哪里。
- 哪些脚本允许被引用。
- 使用哪个版本。
- 如何搜索、修改和删除脚本。

例如未来的 Dorothy 可以写：

```javascript
const weather = require("weather.forecast")
const calendar = require("calendar.today")

emit({
    weather: weather(inputs.city),
    schedule: calendar()
})
```

公共库向宿主请求这两个模块，宿主返回获准使用的源码与确定版本。

第一阶段可以只考虑好入口和脚本身份，不急着实现整个模块系统。

## 五、我甚至建议把它分成三个层次

```text
┌───────────────────────────────────────┐
│           Host Application            │
│      Margo / Dorothy / Others         │
├───────────────────────────────────────┤
│              PTC Runtime              │
│                                       │
│  Tools    Scheduler    State    Output│
│  Hooks    Budget       Modules  Trace │
├───────────────────────────────────────┤
│             Worker Layer              │
│                                       │
│   Process    IPC    Limits    goja    │
└───────────────────────────────────────┘
```

将来即使想支持 QuickJS、Lua 或其他执行引擎，也有机会替换底层 Worker。第一阶段只实现 goja，避免提前承担多运行时兼容成本。

## 六、现有 Margo 任务如何处理

目前 [Margo #321](https://github.com/klarkxy/margo/issues/321) 下的九个子任务中，大部分都可以转为公共库的工作。

| 现有任务 | 建议归属 |
|---|---|
| #322 goja 运行时 | 公共库 |
| #323 Worker 与 IPC | 公共库 |
| #324 资源限制 | 公共库 |
| #325 只读工具与权限 | 公共库接口 + Margo 实现 |
| #326 并发与去重 | 公共调度器 + Margo 缓存策略 |
| #327 输出压缩与证据 | 公共输出机制 + Margo 证据体系 |
| #328 store/load | 公共事务机制 + Margo 持久化 |
| #329 审查流程集成 | Margo |
| #330 对照评测 | Margo |

已经开始的 #332 也不需要浪费，可以作为公共库最初的实现基础。它目前硬编码了 `grep` 和 `read_files`，需要改成通用工具注册机制。

## 七、还有一个值得提前考虑的事情

其实这个库未来的用户可能远远不止 Margo 和 Dorothy。

任何自己实现 Agent Loop 的 Go 项目，都可能需要一个现成的 PTC 运行时。特别是那些已经有自己工具系统、权限系统和模型调用机制的项目。

所以我倾向于从一开始就建立独立仓库、独立 Go Module、独立版本发布周期，同时保持纯 Go、无需额外运行环境的分发方式。

**我建议先确定这个库的产品定位。**

你是希望它成为一个我们自己几个项目共用的基础设施库，还是干脆把它做成一个面向整个 Go Agent 生态的通用开源 PTC SDK？

我个人倾向于后者。两者底层工作量相近，但后者需要从一开始更加重视公共 API、兼容性、文档和开发者体验。

---

**艾薇娜**

我也倾向于后者。那你觉得这个库应该怎么设计？

---

**Codex**

我会把这个库设计成一个 **模型无关、Agent 框架无关、可嵌入、可隔离执行的 PTC Runtime**。

它的目标应该是让一个已经拥有工具调用能力的 Go Agent 项目，花很小的接入成本，就能获得类似 MiniMax Code 的程序化工具调用能力。

而且我希望它能够同时服务三类开发者：

- 正在自己编写 Agent Loop 的开发者。
- 已经拥有成熟 Agent 框架，想增加 PTC 能力的开发者。
- 像 Dorothy 这样，希望将程序化工具调用进一步发展为持久行为系统的开发者。

下面我先用 `ptc-go` 作为暂定项目名。

---

# 一、从开发者体验倒推设计

我认为一个库是否好用，首先得看它最简单的使用方式。

理想情况下，开发者可以这样接入。

```go
package main

import (
    "context"
    "fmt"

    "github.com/klarkxy/ptc-go"
)

type SearchInput struct {
    Query string `json:"query"`
}

func main() {
    if ptc.ServeWorker() {
        return
    }

    engine := ptc.New()
    defer engine.Close()

    engine.Register(ptc.Tool(
        "search",
        "Search documents",
        func(ctx context.Context, in SearchInput) ([]string, error) {
            return searchDocuments(ctx, in.Query)
        },
        ptc.ReadOnly(),
    ))

    result, err := engine.Run(context.Background(), ptc.Request{
        Code: `
            const docs = tools.search({
                query: inputs.query
            })

            emit(docs.filter(x => x.includes("Go")))
        `,
        Inputs: map[string]any{
            "query": "programming languages",
        },
    })

    if err != nil {
        panic(err)
    }

    fmt.Println(result.Output)
}
```

这是拟议的 API，尚未实现。

开发者无需安装 Node.js、配置 Docker、启动独立服务，也不需要引入新的 Agent 框架。

最终仍然编译成一个 Go 可执行文件。

我希望这是整个项目最重要的体验目标之一。

---

# 二、整体架构

```text
┌─────────────────────────────────────────────────────┐
│                   Host Application                  │
│                                                     │
│      Margo       Dorothy       Third-party Agent    │
│                                                     │
│  LLM · Agent Loop · Tools · Permissions · Storage   │
└───────────────────────┬─────────────────────────────┘
                        │ Go API
┌───────────────────────▼─────────────────────────────┐
│                    PTC Engine                       │
│                                                     │
│  ┌─────────────┐ ┌─────────────┐ ┌───────────────┐  │
│  │Tool Registry│ │  Scheduler  │ │ Authorization │  │
│  └─────────────┘ └─────────────┘ └───────────────┘  │
│                                                     │
│  ┌─────────────┐ ┌─────────────┐ ┌───────────────┐  │
│  │    State    │ │   Budget    │ │ Output Policy │  │
│  └─────────────┘ └─────────────┘ └───────────────┘  │
│                                                     │
│  ┌─────────────┐ ┌─────────────┐ ┌───────────────┐  │
│  │    Hooks    │ │    Trace    │ │ Script Loader │  │
│  └─────────────┘ └─────────────┘ └───────────────┘  │
│                                                     │
│                  Worker Manager                     │
└───────────────────────┬─────────────────────────────┘
                        │ Restricted IPC
┌───────────────────────▼─────────────────────────────┐
│               Isolated Worker Process               │
│                                                     │
│                  JavaScript Runtime                 │
│                                                     │
│       tools · inputs · batch · store · load         │
│             emit · console · require*               │
│                                                     │
└─────────────────────────────────────────────────────┘
```

其中 `require` 留到后续阶段。

核心原则有五条：

1. **JavaScript 负责表达程序逻辑。**
2. **Go 宿主负责执行实际能力。**
3. **所有权限和资源限制最终由宿主裁决。**
4. **所有需要长期保留的状态归宿主管理。**
5. **模型只能通过显式提供的接口影响外部世界。**

---

# 三、工具系统是整个库的核心

我觉得这里应该花最多的设计精力。

因为潜在用户很可能已经有自己的工具体系。如果为了接入 PTC，需要把所有工具重新实现一遍，这个库就很难推广。

因此我会同时支持三种接入方式。

## 3.1 原生 Go 函数注册

适合新项目和小型项目。

```go
engine.Register(ptc.Tool(
    "read_file",
    "Read a text file",
    readFile,
    ptc.ReadOnly(),
))
```

通过 Go 类型生成参数 Schema，允许开发者显式覆盖描述和约束。

## 3.2 JSON Schema 注册

适合已经有工具定义的 Agent 框架。

```go
engine.Register(ptc.ToolSpec{
    Name:        "read_file",
    Description: "Read a text file",
    InputSchema: schema,
    Effect:      ptc.EffectRead,
    Handler:     handler,
})
```

这可以直接适配许多已有的工具定义。

## 3.3 动态工具提供者

这是我认为对大型项目最重要的能力。

```go
type ToolProvider interface {
    List(ctx context.Context) ([]ToolSpec, error)

    Describe(
        ctx context.Context,
        name string,
    ) (ToolSpec, error)

    Call(
        ctx context.Context,
        call ToolCall,
    ) (ToolResult, error)
}
```

宿主可以直接接入自己的工具系统。

```go
engine.UseProvider(margoTools)
engine.UseProvider(dorothyActions)
engine.UseProvider(mcpTools)
```

这样 Margo 不需要维护两份工具注册表，Dorothy 也不需要重复实现 Action 层。

MCP 支持可以作为独立适配包提供，核心包无需强制依赖 MCP SDK。

---

# 四、JavaScript SDK 应该尽量小

我们已经从 #113 中看到了一个教训。

如果为了提供 PTC，把几十 KB 的 TypeScript 声明塞进每一次模型请求，就可能抵消 PTC 节约的成本。

我会将运行时基础 API 控制在很小的范围内。

| API | 用途 |
|---|---|
| `inputs` | 当前脚本的只读输入 |
| `tools.xxx()` | 调用宿主工具 |
| `batch()` | 批量调用工具 |
| `emit()` | 输出给模型的结果 |
| `store()` | 保存中间数据 |
| `load()` | 读取中间数据 |
| `console.log()` | 调试输出 |
| `describe()` | 按需获取工具定义 |
| `search()` | 按需搜索工具 |
| `require()` | 后续支持脚本复用 |

例如：

```javascript
const files = tools.find_files({
    pattern: "**/*.go"
})

const results = batch(
    files.map(path => ({
        tool: "read_file",
        args: { path }
    }))
)

const matches = results
    .filter(r => r.ok)
    .filter(r => r.data.includes("TODO"))

store("matches", matches)

emit({
    total: files.length,
    matched: matches.length,
    files: matches.map(r => r.data.path)
})
```

工具返回的结果应当尽量保持原有结构，避免模型为每个调用编写大量解包代码。

普通调用失败采用可捕获的 JavaScript 异常，`batch` 则为每个子调用返回独立的结构化结果。这样单次调用使用自然，批量调用也不会因为一个失败而丢掉其他成功结果。这个细节还值得在 Margo 现有方案上专门验证。

---

# 五、工具发现和提示词生成应该是独立能力

这一点对于通用开源 SDK 尤其重要。

开发者不应该还需要自己研究怎么告诉模型使用 PTC。

我希望库可以直接提供模型无关的工具定义和使用说明。

```go
definition := engine.RunCodeDefinition()

instructions := engine.Instructions()

declarations := engine.Declarations(
    "read_file",
    "grep",
    "list_files",
)
```

宿主自行转换成 OpenAI、Anthropic 或其他协议需要的格式。

同时提供三种工具暴露策略。

| 策略 | 行为 | 适合 |
|---|---|---|
| Static | 一次提供全部工具声明 | 工具很少的项目 |
| Dynamic | 通过搜索和描述发现工具 | 大量 MCP 工具 |
| Hybrid | 高频工具静态提供，长尾工具按需发现 | 通用 Agent |

例如：

```go
engine.SetExposure(ptc.Hybrid(
    "read_file",
    "grep",
    "list_files",
))
```

动态接入的新工具不自动修改已生成的静态声明。宿主可以选择何时刷新工具快照，从而控制自己能够影响的提示词前缀。

这样就能把 #113 中非常有价值的三层工具设计，变成开源库直接提供的能力。

当然，最终模型请求和 prefix cache 命中率仍由接入方及其模型服务决定。

---

# 六、并发调度应该由 Go 完成

首版我依然建议同步 JavaScript 加 Go 批量并发。

不急着引入 Promise、事件循环和后台异步任务。

## 工具副作用分类

```go
const (
    EffectRead Effect = iota + 1
    EffectWrite
    EffectExclusive
)
```

| 分类 | 示例 | 调度方式 |
|---|---|---|
| Read | 文件读取、搜索、查询 | 允许并行 |
| Write | 编辑文件、修改记录 | 串行并建立写屏障 |
| Exclusive | Shell、桌面交互、复杂外部操作 | 独占执行 |

未声明副作用的工具默认按保守策略处理。

## 调度顺序

假设脚本提交：

```text
R1  R2  R3  W1  R4  R5  W2
```

实际执行：

```text
R1 ─────┐
R2 ─────┼── W1 ──┬── R4 ──┐
R3 ─────┘        └── R5 ──┴── W2
```

支持：

- 最大并发数。
- 写操作屏障。
- 按输入顺序返回结果。
- 单次调用超时。
- 整批取消。
- 宿主声明可安全合并的重复读取。
- 不同脚本之间的资源公平调度。

同一个宿主资源可能被多个脚本同时操作，所以调度器还应该允许宿主提供资源作用域，例如仓库、浏览器窗口或工作区。

Margo 主要使用只读能力，Dorothy 可以使用完整调度模式。

---

# 七、状态管理需要有事务语义

这一部分我觉得很有机会成为这个库的特色。

```javascript
const previous = load("last_result")

const current = tools.query()

store("last_result", current)

emit(diff(previous, current))
```

运行中的 `store` 只修改暂存区。

```text
开始执行
    │
读取已有状态
    │
写入暂存区
    │
    ├── 脚本成功 + 宿主接受 ── 提交
    │
    ├── 异常 ──────────────── 丢弃
    │
    ├── 超时 ──────────────── 丢弃
    │
    └── 取消 ──────────────── 丢弃
```

库提供一个可插拔的状态存储接口，以及默认的内存实现。

```go
type StateStore interface {
    Begin(
        ctx context.Context,
        scope string,
    ) (StateTx, error)
}

type StateTx interface {
    Get(key string) (json.RawMessage, error)
    Set(key string, value json.RawMessage) error
    Delete(key string) error
    Commit(ctx context.Context) error
    Rollback() error
}
```

宿主决定状态归属：

| 项目 | Scope |
|---|---|
| Margo | 审查任务、输入快照、Agent 分支 |
| Dorothy 临时 PTC | 会话或任务 |
| Dorothy 持久反射 | 反射实例 |
| 普通 Agent | Session ID |

同时需要支持版本冲突检测、状态配额和宿主延迟确认提交。

有一个边界必须写进 API 文档：**状态事务只能回滚 `store/load` 管理的数据。已经发送的邮件、修改的文件、创建的订单，无法靠回滚 JS 状态撤销。**

外部副作用需要依靠宿主的幂等机制和执行回执处理。

---

# 八、权限、审批与 Hooks

我希望权限机制足够通用，可以适应从只读代码调查到个人 Agent 的完整需求。

```go
engine.Use(
    ptc.Authorize(authorizer),
    ptc.Observe(observer),
)
```

每一次工具调用经过：

```text
工具查找
  ↓
参数校验
  ↓
预算检查
  ↓
权限检查与必要审批
  ↓
进入调度器
  ↓
执行前重新核验
  ↓
调用宿主工具
  ↓
结果检查与记录
  ↓
返回 JavaScript
```

宿主可以决定：

- 自动允许。
- 拒绝。
- 请求用户审批。
- 挂起当前执行，等待未来恢复。

其中前面三种可以作为首版目标，跨进程持久挂起留到后续。

等待用户审批不应消耗脚本计算预算，但仍应有独立的审批期限和取消机制。

权限依据由宿主传入，JavaScript 不能自行指定调用者身份，也不能给自己增加权限。

---

# 九、输出管理值得独立做成一个模块

PTC 的收益很大程度上取决于输出管理。

我希望明确区分四条数据路径。

| 数据路径 | 建议默认值 | 用途 |
|---|---:|---|
| 工具 → JavaScript | 8 MiB | 脚本内部处理 |
| JavaScript → 模型 | 64 KiB | 最终结果 |
| 工具 → UI | 32 KiB | 过程展示 |
| JavaScript → 调试日志 | 16 KiB | 开发与诊断 |

这些是初始建议值，最终根据实测调整，全部允许配置并设置累计上限。

例如：

```go
engine := ptc.New(
    ptc.WithOutputLimits(ptc.OutputLimits{
        ToolResult: 8 << 20,
        Model:      64 << 10,
        Preview:    32 << 10,
        Logs:       16 << 10,
    }),
)
```

模型输出超限时优先进行结构化压缩：

1. 缩短超长字符串，保留头尾。
2. 减少数组元素，保留首尾和遗漏数量。
3. 折叠大型对象。
4. 限制嵌套深度。
5. 返回完整结果的可选引用。

图片、文件等二进制内容可以采用宿主资源引用，避免 Base64 在 JS 堆和 IPC 中反复复制。

至于完整结果是否落盘、能否重新读取、保留多久，由宿主负责。

---

# 十、脚本复用与模块系统

这一点需要从第一天设计好接口。

我建议区分三种程序形态。

### 1. 内联脚本

模型临时编写。

```javascript
const tasks = tools.list_tasks()
emit(tasks.filter(t => t.failed))
```

### 2. 可复用脚本

具有稳定的入口和输入输出。

```javascript
function main(inputs) {
    const tasks = tools.list_tasks(inputs)
    return tasks.filter(t => t.failed)
}
```

### 3. 可导入模块

后续阶段支持。

```javascript
const failedTasks = require("tasks.failed")

function main(inputs) {
    return failedTasks(inputs)
}
```

公共库可以定义统一脚本描述：

```go
type Script struct {
    ID           string
    Version      string
    Source       string
    Entry        string
    Dependencies map[string]ScriptRef
}
```

暂时不实现 `require`，但是首版就支持：

- 直接执行脚本源码。
- 指定入口函数。
- 传入结构化参数。
- 返回结构化结果。
- 在回执中记录脚本身份和版本。

脚本管理、检索、自动学习、版本升级由接入项目负责。

这足以满足 Dorothy 第一阶段的脚本复用需求。

---

# 十一、执行隔离与资源控制

作为开源库，我会比较重视这部分的默认行为。

毕竟我们执行的是模型动态生成的程序。

### 执行模式

| 模式 | 用途 |
|---|---|
| Process | 默认模式，独立 Worker 进程 |
| InProcess | 明确选择的可信脚本、开发测试场景 |

生产场景无法建立所要求的隔离时，应当明确失败，不能静默降级到进程内执行。

### 资源预算

```go
type Limits struct {
    ScriptBytes      int64
    MemoryBytes      int64

    ComputeTime      time.Duration
    WallTime         time.Duration
    ToolTimeout      time.Duration

    MaxCalls         int
    MaxConcurrency   int
    MaxStackDepth    int

    MaxInputBytes    int64
    MaxOutputBytes   int64
    MaxStateBytes    int64
}
```

Worker 默认不获得：

- 宿主凭据。
- 文件系统操作接口。
- Shell。
- 网络接口。
- 任意 Go 对象。
- Node.js 模块加载能力。

另外需要明确区分独立进程、资源限制和操作系统级安全沙箱。独立 Worker 可以提供故障隔离，但其本身无法保证完整的安全隔离。

---

# 十二、可观测性应该内置

开发者一定会关心 PTC 到底有没有节省成本。

因此 `Run()` 应当返回完整的结构化执行统计。

```go
type Result struct {
    Output   json.RawMessage
    Status   Status
    Partial  bool
    Usage    Usage
    Calls    []CallReceipt
    Warnings []Warning
}
```

例如一次执行的统计结果：

```json
{
  "duration_ms": 342,
  "compute_ms": 12,
  "tool_calls": 24,
  "failed_calls": 1,
  "peak_concurrency": 4,
  "tool_result_bytes": 1832456,
  "output_bytes": 3219,
  "state_bytes": 8421
}
```

这样宿主就能统计脚本处理了多少数据，最终向模型交付了多少数据。

真实 token 节省量和任务成功率仍需要结合模型请求和对照实验计算。

库同时提供事件订阅接口，方便实现 UI、审计、日志和 OpenTelemetry 适配。

---

# 十三、仓库结构

我会尽量让公共 API 集中，内部实现按职责拆分。

```text
ptc-go/
├── go.mod
├── README.md
├── LICENSE
│
├── engine.go
├── options.go
├── tool.go
├── provider.go
├── request.go
├── result.go
├── limits.go
├── state.go
├── hooks.go
├── script.go
├── errors.go
├── worker.go
│
├── internal/
│   ├── js/
│   ├── worker/
│   ├── ipc/
│   ├── scheduler/
│   ├── budget/
│   ├── output/
│   ├── schema/
│   └── isolation/
│
├── prompt/
│   ├── instructions.go
│   └── declarations.go
│
├── adapters/
│   └── mcp/
│
├── examples/
│   ├── basic/
│   ├── parallel/
│   ├── existing-tools/
│   ├── stateful/
│   ├── reusable-script/
│   └── approval/
│
├── benchmarks/
│
└── docs/
    ├── architecture.md
    ├── javascript-api.md
    ├── security.md
    ├── integration.md
    └── compatibility.md
```

普通用户只需要导入一个包。

内部 IPC、goja、Worker 等实现细节都不进入稳定公共 API，方便以后更换实现。

---

# 十四、版本路线

我不会一开始就把它做成一个庞大的 Agent 平台。

### v0.1 — 可用的独立执行引擎

- goja 同步执行。
- 独立 Worker。
- 类型化工具注册与动态 Provider。
- inputs、tools、batch、emit。
- store/load 与事务提交。
- 权限检查与资源限制。
- 并发读取与串行写入。
- 结构化输出限制。
- 脚本入口与参数化复用。
- 基础执行统计。
- Windows、Linux 实际验证。

目标是 Margo 和 Dorothy 都能够真实接入。

### v0.2 — 完善 Agent 集成

- 工具搜索和按需发现。
- 自动生成 TypeScript 声明。
- 稳定的工具快照。
- MCP 适配器。
- 审批等待。
- 完整事件流。
- 二进制资源引用。
- 结构化分页回读。

### v0.3 — 脚本生态

- `require`。
- 模块依赖与版本锁定。
- 调用链追踪。
- 跨模块共享预算。
- 脚本编译缓存。
- 模块权限约束。

### v1.0 — 稳定公共 API

经过至少 Margo 和 Dorothy 两个不同类型的真实项目验证，再冻结公共接口和兼容性承诺。

持久化工作流、跨进程执行恢复、多语言运行时，我建议暂时保留为研究方向，等真实需求明确后再决定是否进入公共库。

---

# 十五、我觉得最需要我们达成共识的一件事

这个库究竟应该把自己的边界划在哪里？

目前我认为有三个选择。

| 定位 | 提供的能力 |
|---|---|
| A. JavaScript Sandbox | 安全执行 JS，允许注册 Go 函数 |
| B. PTC Runtime | A + 工具系统、并发、状态、权限、输出、模型工具定义 |
| C. Agent Runtime | B + 持久工作流、事件系统、Agent 调度、模型调用 |

**我推荐 B。**

A 的话，开发者接入后依然需要自己实现大量 PTC 特有的逻辑，市面上也已经有较多类似的执行引擎。

C 的话，很容易和 Dorothy、Margo 自身的架构发生重叠，最后演变成又一个 Agent 框架。

B 恰好能够解决一个独立而完整的问题。

我甚至想好了它的 README 第一段可以怎么写：

> **ptc-go — Programmatic Tool Calling for Go**
>
> Let language models compose your existing tools with JavaScript. Run isolated programs, execute tools concurrently, keep intermediate data out of context, and stay in control of permissions, state, and resource limits.
>
> Pure Go. Single binary. Bring your own agent.

**让任何 Go Agent 都能低成本地获得一套完整的 PTC 能力，同时保留自己的架构和控制权。**

我觉得这个定位很有价值。

---

**艾薇娜**

B，A太多了，C越界了。

---

**Codex**

那就确定 **B，独立的通用 PTC Runtime**。

我建议把下面几条作为项目长期遵循的设计原则：

- **模型无关**：不依赖任何模型供应商或推理协议。
- **框架无关**：不接管 Agent Loop，不要求宿主重新实现工具。
- **宿主拥有最终控制权**：身份、权限、存储和业务策略由宿主决定。
- **开箱即用**：提供合理的默认实现，允许高级用户按需替换。
- **纯 Go、单文件分发**：不要求额外安装运行环境。
- **脚本可复用**：从第一版支持参数化脚本，为未来模块系统预留空间。

以后判断一个功能是否应该进入公共库，可以问一句：

> 一个完全不了解 Margo 和 Dorothy 的第三方 Agent 开发者，是否也需要这项能力？

---

接下来我想讨论一个会直接影响整个库架构的问题。

## PTC 是否应该主动支持工具的分层暴露？

也就是 #113 中 MiniMax 最值得借鉴的设计。

假设开发者注册了 100 个工具：

```go
engine.Register(
    ReadFile,
    WriteFile,
    Grep,
    Bash,
    AskUser,
    SpawnAgent,
    // 还有大量 MCP 工具
)
```

我希望开发者可以简单地声明：

```go
engine.Expose(
    ptc.Native("ask_user", "spawn_agent"),
    ptc.Builtin("read_file", "write_file", "grep", "bash"),
    ptc.Deferred("mcp_*"),
)
```

然后由库自动生成：

| 层级 | 模型如何使用 |
|---|---|
| Native | 直接进行原生工具调用 |
| Builtin | 在 `run_code` 中直接调用，静态提供类型声明 |
| Deferred | 搜索并获取定义后，在程序中调用 |

甚至可以直接获得：

```go
tools := engine.ToolDefinitions()
prompt := engine.Instructions()
```

开发者将它们交给自己的模型调用层就行。

**我倾向于把这项能力做进公共库，而且作为核心卖点之一。**

因为执行 JavaScript 只是 PTC 的基础。如何让模型高效地使用 PTC，如何降低工具定义开销、减少无效往返、保持提示词前缀稳定，才是一个专门的 PTC 库能够为开发者创造的额外价值。

你觉得这部分也应该由我们负责到这个程度吗？

---

**艾薇娜**

那你建议是一个单独的开源仓库，还是doro的一个子包？

---

**Codex**

**我明确建议单独建立一个开源仓库，使用独立的 Go Module。**

既然我们已经确定了 B 的定位，那么 PTC 和 Dorothy 就应该是两个独立的项目。

| 维度 | Dorothy 子包 | 独立仓库 |
|---|---|---|
| Margo 引用 | 依赖 Dorothy 的模块 | 直接依赖 PTC |
| 第三方接入 | 容易被视为内部组件 | 定位清晰 |
| 版本发布 | 容易与 Dorothy 耦合 | 独立版本周期 |
| 依赖管理 | 需要额外隔离 | 天然独立 |
| 社区贡献 | 需要了解 Dorothy 仓库 | 只需关注 PTC |
| 架构边界 | 容易混入业务逻辑 | 更容易保持通用性 |
| 初期开发成本 | 较低 | 略高 |

而且现在有两个真实消费者，已经具备了独立建库的条件。

## 我建议的项目关系

```text
github.com/klarkxy/
│
├── ptc-go          通用 PTC Runtime
│     ▲
│     │
│     ├── margo     自动化代码审查 Agent
│     │
│     └── dorothy   通用个人 Agent
│
└── ...
```

两个项目分别通过 Go Module 引用：

```go
require github.com/klarkxy/ptc-go v0.1.0
```

本地联合开发时用 `go.work`，三个仓库可以同时修改和测试，无需每次都发布新版本。

## 还有一个重要的好处

独立仓库能迫使我们保持架构克制。

例如以后 Dorothy 需要反射持久化、事件触发、Segment DAG 状态继承时，我们就会自然地考虑如何通过公共接口实现，避免把这些业务逻辑直接塞进执行引擎。

这对于一个长期维护的基础设施项目很有价值。

## 仓库命名

既然准备正式开源，我觉得也可以认真考虑一下名字。

| 名称 | 特点 |
|---|---|
| **`ptc-go`** | 直观，便于搜索，定位明确 |
| `goptc` | 简短，符合 Go 生态习惯 |
| `toolscript` | 强调工具脚本化 |
| `toolvm` | 强调工具执行环境 |
| `codemode-go` | 已有同类项目使用，不建议 |

我个人首选 **`ptc-go`**，Go 包名用 `ptc`。

项目描述可以直接定为：

> **Programmatic Tool Calling runtime for Go. Pure Go, isolated execution, concurrent tools, and host-controlled permissions.**

这样 Dorothy 和 Margo 都是它的首批真实用户，未来其他开发者也可以独立使用。

---

**艾薇娜**

go-ptc或者goptc？

---

**Codex**

我更推荐 **`go-ptc`**。

| 名称 | 特点 |
|---|---|
| `go-ptc` | 分词清晰，容易识别，适合独立开源项目 |
| `goptc` | 更紧凑，但连续五个字母，辨识度稍弱 |

而且 `go-ptc` 和 Go 生态中常见的 `go-redis`、`go-git`、`go-mcp` 命名风格一致。

建议定为：

- **仓库名**：`go-ptc`
- **Module**：`github.com/klarkxy/go-ptc`
- **包名**：`ptc`
- **项目名**：Go PTC

```go
import "github.com/klarkxy/go-ptc"

engine := ptc.New()
```

简洁、直观，第三方开发者看到名字就知道是做什么的。

---

**艾薇娜**

行，那就叫go-ptc吧。你帮我在GitHub上建个公开仓库，把刚才讨论的设计和具体任务拆成一串issue挂上去，跟margo和dorothy这边的相关issue关联起来。

---

**艾薇娜**

doro这边的我们等明天再来处理， margo那边正在施工中，我们先不动，等那边施工完了以后整体搬过来，然后在那个基础上再改

---

**Codex**

公开仓库已创建：[**klarkxy/go-ptc**](https://github.com/klarkxy/go-ptc)。

共发布 **1 个设计总单 + 19 个子任务**，已核验全部正文及 GitHub 原生父子任务关系。

| Issue | 内容 |
|---|---|
| [#1](https://github.com/klarkxy/go-ptc/issues/1) | 总体架构设计与实施路线 |
| [#6](https://github.com/klarkxy/go-ptc/issues/6) | **等待 Margo 完工，整体迁入并验证** |
| #2–5 | 公共 API、goja、工具注册、Worker |
| #7–12 | 隔离、权限、并发、状态、输出、可观测性 |
| #13–14 | 两类宿主的接入验证 |
| #15–18 | 工具发现、MCP、审批、大结果回读 |
| [#19](https://github.com/klarkxy/go-ptc/issues/19) | `require` 与脚本模块复用 |
| [#20](https://github.com/klarkxy/go-ptc/issues/20) | v1 兼容性及发布准备 |

### 当前安排

- **Margo**：继续现有施工，完工后整体迁入。
- **Dorothy**：留到明天讨论。
- **go-ptc**：暂不施工，等待迁入后再进行通用化改造。

总单已关联两个项目的相关议题。没有修改上游 issue、PR 或代码，也没有提前迁入任何实现。

---

**艾薇娜**

我感觉go-ptc还需要另一层意思，作为一个PTC的MCP给别的agent用，你觉得要搞么？不然我每个插件都要单独做一个了，大概

---

**Codex**

我觉得**非常值得做，而且应该把它作为 go-ptc 的第二种正式产品形态。**

之前我们设计的是一个供开发者嵌入的 PTC Runtime，但实际上还有大量用户没有能力修改 Agent 本身的代码，却希望自己的 Agent 拥有 PTC 能力。

MCP 恰好可以解决这个问题。

## 一、一个核心，两种使用方式

| 产品形态 | 面向用户 | 接入方式 |
|---|---|---|
| **go-ptc SDK** | Agent 开发者 | Go Module |
| **go-ptc MCP Server** | Agent 使用者、插件开发者 | MCP 配置 |

两者共用同一个运行时。

```text
 Margo          Dorothy             其他 Go Agent
   │               │                     │
   └───────────────┼─────────────────────┘
                   │ Go SDK
                   ▼
            ┌──────────────┐
            │    go-ptc    │
            │   Runtime    │
            └──────────────┘
                   ▲
                   │
            ┌──────────────┐
            │ go-ptc MCP   │
            └──────────────┘
                   ▲
                   │ MCP
   ┌───────────────┼─────────────────────┐
   │               │                     │
 Codex        Claude Code               DSH
```

Margo 和 Dorothy 可以直接嵌入，其他支持 MCP 的 Agent 可以直接安装使用。

## 二、真正有价值的是 MCP 聚合能力

我猜你想到的也是这一点。

假设你开发了十几个插件，每个插件都有自己的工具。你肯定不希望每个插件都单独实现一次 PTC。

那么我们可以让 go-ptc MCP 同时充当 MCP Client 和 MCP Server。

```text
                Agent
                  │
                  │ MCP
                  ▼
          ┌───────────────┐
          │  go-ptc MCP   │
          │               │
          │  tool_search  │
          │  run_code     │
          │  script_run   │
          │               │
          │  PTC Runtime  │
          └───────┬───────┘
                  │
       ┌──────────┼──────────┐
       │          │          │
    GitHub      Browser     自研插件
      MCP         MCP         MCP
       │          │          │
    50 tools   30 tools   100 tools
```

即使底下挂了 180 个工具，模型顶层也只需要看到几个工具。

更重要的是，**模型可以在同一段程序中跨插件组合调用。**

例如：

```javascript
const issues = tools.github.list_issues({
    repo: "klarkxy/dorothy"
})

const notes = tools.memory.search({
    query: "反射设计"
})

const related = issues.filter(issue =>
    notes.some(note => note.issue_id === issue.id)
)

emit(related)
```

GitHub 插件完全不需要知道记忆插件的存在，两者也无需分别实现 PTC。

## 三、使用者只需要配置一次

假设我们提供一个独立可执行文件：

```bash
go-ptc serve --config ptc.json
```

配置文件可以是：

```json
{
  "mcpServers": {
    "github": {
      "command": "github-mcp-server",
      "args": ["stdio"]
    },
    "browser": {
      "command": "browser-mcp"
    },
    "memory": {
      "command": "memory-mcp"
    }
  },
  "runtime": {
    "maxConcurrency": 4,
    "timeoutMs": 30000,
    "memoryMiB": 64
  }
}
```

然后在支持 stdio MCP 的 Agent 中只需要注册：

```json
{
  "mcpServers": {
    "ptc": {
      "command": "go-ptc",
      "args": ["serve", "--config", "ptc.json"]
    }
  }
}
```

这里有一个重要的协议限制需要注意。

按照 [MCP 官方架构](https://modelcontextprotocol.io/specification/latest/architecture)，普通 MCP Server 无法自动访问同一个 Agent 已经连接的其他 MCP Server，也无法天然调用 Agent 的内置工具。

所以需要让 go-ptc 自己连接这些下游 MCP，或者由 Agent 主动提供工具桥接接口。

如果一个插件只提供某个 Agent 专属的内部 API，仍然需要相应的适配器。

## 四、我们甚至可以提供独立的脚本管理能力

之前我们讨论的脚本复用，在这里又有了一个新的价值。

```text
~/.go-ptc/
├── config.json
├── scripts/
│   ├── github/
│   │   ├── check-pr.js
│   │   └── list-failed-ci.js
│   ├── browser/
│   │   └── extract-article.js
│   └── common/
│       └── summarize.js
└── state/
```

假设我今天在 Codex 中编写了一个查询 PR 的程序，保存成脚本。

明天切换到 Claude Code 或 DSH，连接同一个配置，就可以复用这段程序。

这样一来，脚本甚至可以跨 Agent 复用。

不过共享脚本和共享状态需要分开设计。默认可以共享获准的脚本源码，运行状态、凭据和授权仍按客户端及工作区隔离。

## 五、架构上也不需要突破我们刚才确定的 B 定位

我会将仓库设计调整为：

```text
go-ptc/
├── engine.go
├── tool.go
├── state.go
├── script.go
│
├── internal/
│   ├── js/
│   ├── worker/
│   ├── scheduler/
│   └── isolation/
│
├── mcp/
│   ├── client/        下游 MCP 接入
│   ├── server/        对外提供 PTC
│   └── registry/      多服务工具聚合
│
├── cmd/
│   └── go-ptc/        独立可执行文件
│
└── examples/
```

同一个仓库、同一套执行引擎、同一个版本体系。

我们已经创建的 [#16 MCP 适配器](https://github.com/klarkxy/go-ptc/issues/16) 目前只覆盖了下游 MCP 接入，距离完整的独立 MCP Server 还差一半。

我也查了一下，已有 [mcpfold](https://pkg.go.dev/github.com/henomis/mcpfold) 在做类似的 MCP 聚合与 JavaScript Code Mode，说明这种产品形态确实有实际需求。我们可以重点做好 Worker 隔离、权限、并发调度、状态和脚本复用。

---

## 六、我还想再往前推一步

既然要做成独立的 MCP Server，我们是否应该考虑让它同时支持 **CLI 工具接入**？

例如：

```json
{
  "tools": {
    "git_status": {
      "command": "git",
      "args": ["status", "--porcelain"],
      "readOnly": true
    },
    "list_prs": {
      "command": "gh",
      "args": ["pr", "list", "--json", "number,title"],
      "readOnly": true,
      "output": "json"
    }
  }
}
```

使用预先注册、参数受约束的命令，而非向脚本开放任意 Shell。

这样整个项目就有了三种能力来源：

- **Go 函数**，开发者原生注册。
- **MCP Server**，直接复用现有插件。
- **CLI 工具**，通过配置接入已有程序。

上层统一提供 PTC。

这意味着你以后开发一个新插件，甚至只需要提供一个结构化 CLI，就有机会让所有支持 MCP 的 Agent 使用它，并且天然获得 PTC 编排能力。

**我认为这个方向值得搞。甚至从开源推广的角度看，独立 MCP Server 可能比 Go SDK 更容易获得用户。**

---

**艾薇娜**

行，CLI也可以支持。把这部分设计和具体任务也拆成一串issue挂到go-ptc上去吧，跟之前的任务关联起来。

---

**Codex**

已发布到 [klarkxy/go-ptc](https://github.com/klarkxy/go-ptc)，共 **1 个设计总单 + 11 个子任务**。

### [#23 独立 MCP Server 与 CLI 工具接入设计](https://github.com/klarkxy/go-ptc/issues/23)

| Issue | 任务 |
|---|---|
| [#24](https://github.com/klarkxy/go-ptc/issues/24) | `serve` 命令、配置契约与单文件分发 |
| [#25](https://github.com/klarkxy/go-ptc/issues/25) | 多个下游 MCP 服务聚合 |
| [#26](https://github.com/klarkxy/go-ptc/issues/26) | CLI 命令注册与类型化参数 |
| [#27](https://github.com/klarkxy/go-ptc/issues/27) | CLI 进程执行、超时与取消 |
| [#28](https://github.com/klarkxy/go-ptc/issues/28) | 对外提供 stdio MCP 服务 |
| [#29](https://github.com/klarkxy/go-ptc/issues/29) | 跨插件发现与组合调用 |
| [#30](https://github.com/klarkxy/go-ptc/issues/30) | 权限、审批与调用审计 |
| [#31](https://github.com/klarkxy/go-ptc/issues/31) | 客户端及工作区状态隔离 |
| [#32](https://github.com/klarkxy/go-ptc/issues/32) | 跨 Agent 脚本复用 |
| [#33](https://github.com/klarkxy/go-ptc/issues/33) | 多客户端、MCP、CLI 端到端验收 |
| [#34](https://github.com/klarkxy/go-ptc/issues/34) | 接入指南、插件示例与兼容性文档 |

### 关联关系

```text
#1  Go PTC 总体设计
 ├── 原有运行时任务
 └── #23 MCP Server 与 CLI
      └── #24–34
```

已核验全部正文、标签和 GitHub 原生父子关系，并在 [#16](https://github.com/klarkxy/go-ptc/issues/16#issuecomment-7941851744) 补充了职责划分。

首版按本地 stdio 服务规划，支持 Go 函数、MCP、CLI 三种能力来源。所有任务继续遵守 **#6 等待 Margo 完工后整体迁入** 的前置条件。

没有改动 Margo 和 Dorothy，也没有提前启动开发。

---

**艾薇娜**

那go-ptc怎么保证不同应用里用不同的工具、MCP列表呢？这块怎么让agent自己注册进来呢？还是不管了？

---

**Codex**

这块我觉得必须管，而且我们之前的设计确实漏掉了一个重要的概念：**Profile（配置档案）**。

假设你同时在使用 Codex、Claude Code、DSH 和 Dorothy，显然不应该让它们默认拥有完全相同的工具和权限。

我建议分三个层次解决这个问题。

## 一、应用级：Profile

允许同一个 go-ptc 使用不同的配置档案。

```text
~/.go-ptc/
├── config.json
├── providers/
│   ├── github.json
│   ├── browser.json
│   ├── memory.json
│   └── filesystem.json
├── profiles/
│   ├── codex.json
│   ├── claude.json
│   ├── dsh.json
│   └── dorothy.json
└── scripts/
```

工具定义可以共享，各应用自行选择启用哪些。

```json
{
  "name": "codex",
  "providers": [
    "github",
    "filesystem"
  ],
  "scripts": [
    "coding.*"
  ]
}
```

```json
{
  "name": "dorothy",
  "providers": [
    "github",
    "browser",
    "memory"
  ],
  "scripts": [
    "personal.*",
    "coding.*"
  ]
}
```

各应用注册 MCP 时指定 Profile。

```bash
go-ptc serve --profile codex
```

```bash
go-ptc serve --profile dorothy
```

这样插件只需要配置一次，各个 Agent 可以独立组合使用。

## 二、会话级：允许 Agent 自主发现和启用工具

我觉得你说的「让 Agent 自己注册进来」，可以进一步区分为两种行为。

### 1. 启用已有工具

例如 Dorothy 正在处理一个 GitHub 任务，发现当前还没有加载 GitHub 工具。

```javascript
providers.search("GitHub")

providers.enable("github")

const issues = tools.github.list_issues({
    repo: "klarkxy/dorothy"
})
```

go-ptc 可以按需启动对应的 MCP Server，任务结束后回收。

只要这个 Provider 已经在当前 Profile 的授权范围内，就可以由 Agent 自主完成。

### 2. 注册全新的工具

例如 Agent 发现本机存在一个有用的 CLI，想把它注册为新的工具。

我建议允许 Agent **提交注册申请**，由宿主根据策略决定是否批准。

| 操作 | 建议权限 |
|---|---|
| 搜索已有 Provider | 自主 |
| 查看工具定义 | 自主 |
| 启用已获授权的 Provider | 自主 |
| 暂时停用某个 Provider | 自主 |
| 保存参数化脚本 | 按脚本库权限 |
| 注册新的 CLI 或 MCP | 需要宿主授权 |
| 扩大已有工具权限 | 需要宿主授权 |
| 修改其他应用的 Profile | 默认禁止 |

尤其不能让模型通过注册新 CLI 获得原本没有的任意命令执行能力。

## 三、宿主级：Agent 应用主动注册自己的工具

这一层我认为更加重要。

例如 DSH 本身已经拥有：

```text
read_file
write_file
grep
bash
task
```

这些工具是 DSH 内部实现的，go-ptc MCP 无法直接看到。

如果 DSH 愿意主动接入，我们可以提供一种**反向工具注册机制**。

```text
             DSH Agent
                 │
        ┌────────┴────────┐
        │                 │
     MCP 调用          工具桥接
        │                 │
        ▼                 ▼
            go-ptc
                │
       ┌────────┼────────┐
       │        │        │
    DSH 工具   MCP 工具  CLI 工具
```

DSH 将自己的工具定义和调用通道提供给 go-ptc，脚本执行到这些工具时，再回调 DSH 实际执行。

这样可以保留 DSH 自身的权限审批、文件访问限制、工作区和执行记录。

这需要宿主配合，可以通过 SDK 或额外的本地通信协议实现。普通 MCP 客户端不一定具备这种能力。

## 四、最终的工具列表如何确定？

我会设计成四个层次：

```text
全局 Provider 注册表
          │
          ▼
应用 Profile 允许的能力
          │
          ▼
当前工作区允许的能力
          │
          ▼
当前会话实际启用的能力
```

上层授权决定最大范围，下层可以进一步缩小范围。

动态注册的宿主工具也受到相同的权限约束。

---

## 五、不过我还有一个更大胆的想法

我们是否真的需要让用户手动维护那么多 Profile？

因为大部分 Agent 应用本身就有自己的 MCP 配置。

理论上，我们可以提供一个配置导入命令，例如：

```bash
go-ptc import codex
go-ptc import claude
go-ptc import dsh
```

读取对应应用已有的 MCP 定义，转换成独立 Profile，经过用户确认后启用。

这样用户就不用把已有的 MCP 配置重新写一遍。敏感凭据则保留引用，避免复制明文。

---

**我的建议是 Profile 必须做，动态启用也值得做，反向工具注册可以留到后续。**

但我想先确认一下你的实际设想。

你说的让 Agent 自己注册进来，是希望：

- **A.** Codex、DSH 等应用能够把自己已有的工具和 MCP 自动提供给 go-ptc。
- **B.** 模型在执行任务时，能够自主发现、安装、注册新的工具和 MCP。
- **C.** 两者都要，让 go-ptc 逐渐成为各个应用共用的工具管理中心。

我比较倾向于 A，同时支持 B 中已获授权能力的动态启用。C 则需要谨慎考虑是否超出了我们之前确定的 PTC Runtime 定位。

---

**艾薇娜**

我们从第一性角度触发，不要从现有机制角度触发来考虑这个问题。用户拿到我们这个产品，注册了一个MCP，那他想解决啊很么问题

---

**Codex**

我觉得我们应该先忘掉 Profile、工具注册、MCP 聚合这些实现方案。

假设我是一个普通用户，我听说 PTC 能让 Agent 更高效地工作，于是我安装了 go-ptc，给自己的 Agent 注册了这个 MCP。

**我期待的是，我原来的 Agent 突然学会了用编程的方式调用它原来就会使用的工具。**

就这么简单。

比如我原来有一个 Agent，已经配置好了 GitHub、浏览器、文件系统、数据库等工具。

我让它：

> 帮我看看最近一周所有合并的 PR，找出没有关联 Issue 的，按作者分类统计。

原来它可能需要几十次模型调用。

安装 go-ptc 以后，它可以写一段程序，一次性完成查询、遍历、过滤和统计，只把最终结果交给模型。

整个过程中，我作为用户：

- 不想重新配置已有的 MCP。
- 不想重新填写凭据。
- 不想重新定义工具权限。
- 不想了解哪些工具支持 PTC。
- 不想为了不同的 Agent 维护多套配置。
- 甚至不想改变原来的使用习惯。

我只是希望它变得更快、更省 Token、更聪明地使用工具。

## 那么，我们之前的设计可能有些偏了

我们之前设想的使用流程是：

```text
安装 go-ptc
    ↓
把已有 MCP 重新配置到 go-ptc
    ↓
配置 CLI 工具
    ↓
配置权限和 Profile
    ↓
让 Agent 使用 go-ptc
```

而用户真正期待的流程可能是：

```text
安装 go-ptc
    ↓
Agent 获得 PTC 能力
```

这中间的差距非常大。

## 再往深一层想

用户其实已经拥有了工具，已经解决了工具的发现、安装、认证和授权问题。

他缺少的是什么？

**他缺少一个能够将现有工具组合成程序的执行环境。**

所以从产品职责来看，最理想的形态应该是：

```text
Agent 已经拥有的全部工具
            │
            ▼
         go-ptc
            │
            ▼
  模型获得程序化调用这些工具的能力
```

至于这些工具来自哪里，是 Agent 内置的、用户安装的 MCP、插件提供的，还是某个 CLI，理想情况下都不需要用户关心。

这样一来，不同应用使用不同工具的问题也自然解决了。哪个 Agent 调用我，我就使用哪个 Agent 提供的工具集合及其当前权限。

## 但这里出现了一个真正的产品问题

如果我们认可这个出发点，那么 MCP 协议本身能否满足这种体验，就成为了值得研究的问题。

普通 MCP Server 无法天然获得宿主 Agent 的其他工具及调用权限。这意味着我们之前考虑的 MCP 聚合器，实际上是在弥补协议能力的缺口。

也许我们应该把优先级重新排列一下：

1. **第一目标：让 Agent 能够程序化调用它已经拥有的工具。**
2. 第二目标：让不具备原生 PTC 支持的 Agent 尽可能低成本地获得这种能力。
3. 第三目标：为缺少工具接入能力的场景提供 MCP 聚合和 CLI 适配。

我甚至觉得，之前我们讨论的 Profile 管理、自动安装插件、跨应用工具管理，都可以暂时放到一边。

---

不过还有一个更基础的问题。

**用户安装 go-ptc，究竟是希望自己的 Agent 获得编程执行能力，还是希望自己已经拥有的工具获得被程序化调用的能力？**

这两个目标看起来很像，但会导向不同的产品形态。

我目前认为后者才是核心。因为绝大多数 Coding Agent 本来就已经能够写程序、执行程序了。它们真正缺少的是在程序里直接调用自己已有的工具，并且继续沿用原来的身份、上下文和权限。

---

**艾薇娜**

那其实，不应该是一个MCP，而是一个agent plugin，我记得有个新协议的1.1的

---

**Codex**

你记得没错！我查到了，叫 **[Agent Plugins Specification 1.1.0](https://agent-plugins.org/specification)**，已经正式发布了。

而且我觉得这个方向值得重新审视我们刚才确定的产品形态。

## 1.1 提供了什么？

它定义了一套跨 Agent 的插件标准，允许一个插件同时包含：

| 组件 | 用途 |
|---|---|
| Skills | 教模型如何使用某项能力 |
| MCP Servers | 提供可调用的工具 |
| Hooks | 参与 Agent 的执行生命周期 |
| Extensions | 扩展客户端特有的能力 |

尤其是 1.1 新增的标准化 Hooks，支持以下事件：

- `SessionStart`
- `UserPromptSubmit`
- `PreToolUse`
- `PostToolUse`
- `Stop`

来源：[Agent Plugins 1.1 官方规范](https://github.com/agentplugins/agent-plugins-spec/blob/main/spec/1.1.0.md)。

## 这意味着 go-ptc 可以直接做成一个 Agent Plugin

```text
go-ptc-plugin/
├── plugin.json
├── mcp.json
├── hooks.json
├── skills/
│   └── ptc/
│       └── SKILL.md
└── bin/
    └── go-ptc
```

用户安装一次插件，就可以同时获得：

- **Skill**：告诉模型什么时候应该使用 PTC，如何编写程序。
- **MCP**：提供实际的程序执行入口。
- **Hooks**：参与会话初始化、工具调用观察等过程。
- **Extensions**：在支持的宿主中集成原生工具调用能力。

这比让用户手动注册一个 MCP 完整得多。

## 但是，有一个关键问题还没有解决

我特意核对了 1.1 的规范。

**它仍然没有标准化插件主动枚举和调用宿主已有工具的接口。**

`PreToolUse` 和 `PostToolUse` 可以观察宿主正在进行的工具调用，前者还能参与权限决策，但无法凭此主动发起一次新的宿主工具调用。

换句话说：

| 能力 | Agent Plugins 1.1 |
|---|---|
| 安装时携带 MCP | ✅ |
| 携带 PTC 使用说明 | ✅ |
| 观察已有工具调用 | ✅ 支持相应 Hooks 的客户端 |
| 参与调用前权限决策 | ✅ 支持相应 Hooks 的客户端 |
| 获取宿主完整工具目录 | ❌ 未标准化 |
| 主动调用宿主已有工具 | ❌ 未标准化 |
| 自动继承宿主工具权限 | ❌ 未标准化 |

不过，规范的 Extensions 机制为这类能力预留了扩展空间。

## 我现在倾向于这样的产品架构

```text
                 go-ptc
                    │
          ┌─────────┴─────────┐
          │                   │
        Go SDK           Agent Plugin
          │                   │
     原生嵌入应用       ┌──────┼──────┐
                      │      │      │
                    Skill   MCP   Hooks
                             │
                        PTC Runtime
                             │
                   ┌─────────┴─────────┐
                   │                   │
              宿主工具桥接         独立工具来源
              Extensions           MCP / CLI
```

之前拆的 MCP 和 CLI 任务仍然有价值，只是 MCP 在这里成为了插件内部的一个组件。

---

## 我觉得我们可能还可以更进一步

既然 Agent Plugins 1.1 已经允许定义共享扩展，我们甚至可以考虑设计一个专门的 **Host Tools Extension**。

由宿主提供三个核心操作：

```text
tools.list()
tools.describe(name)
tools.call(name, arguments)
```

插件获得当前会话被允许使用的工具集合，实际执行仍然由宿主完成，沿用宿主的身份、权限、审批和执行记录。

如果多个 Agent 支持这个扩展，go-ptc 就可以真正实现一次安装、自动获得当前 Agent 已有工具的程序化调用能力。

当然，这需要客户端实现相应扩展，单靠我们发布插件还做不到。

**我现在认为，go-ptc 对普通用户的主要交付形态应该是 Agent Plugin，对开发者的主要交付形态是 Go SDK。MCP 则作为其中的标准通信和兼容机制。**

这也更符合我们刚才从第一性原理出发得出的产品目标。

---

**艾薇娜**

那就无所谓了，对于我们动不了的东西，也没必要动。虽然我们自己也可以原生做一套read、write、edit放里面。目前这个拿不到所有工具我觉得是正常现象。只不过用户的MCP从接入agent，变成接入我们自己。
对了，plugins那个是开源的么？我可以去丢个 issue说明一下这个接口吗？

---

**Codex**

是开源的，而且它是一个社区治理、厂商中立的开放标准。

- **官方仓库**：[agentplugins/agent-plugins-spec](https://github.com/agentplugins/agent-plugins-spec)
- **规范与文档**：CC BY 4.0
- **源码与 Schema**：Apache 2.0

详见[许可证说明](https://github.com/agentplugins/agent-plugins-spec/blob/main/LICENSE.md)。

不过我看了他们的 [CONTRIBUTING.md](https://github.com/agentplugins/agent-plugins-spec/blob/main/CONTRIBUTING.md)，新功能提案建议先发 **[GitHub Discussions · Ideas](https://github.com/agentplugins/agent-plugins-spec/discussions/categories/ideas)**，Issue 主要用于规范缺陷和歧义。

我查了一下现有议题，没有发现完全相同的提案。

## 我觉得非常值得提

甚至可以把 go-ptc 作为一个真实的需求案例。

建议标题：

> **Proposal: Optional Host Tool Access for Agent Plugins**

核心诉求是允许经过授权的插件，在当前 Agent 会话中获得三项能力。

| 接口 | 能力 |
|---|---|
| `tools.list()` | 获取当前允许插件使用的工具列表 |
| `tools.describe(name)` | 获取工具定义和参数 Schema |
| `tools.call(name, args)` | 请求宿主执行指定工具 |

同时明确几个原则：

- 由客户端决定是否支持该扩展。
- 宿主决定哪些工具可以提供给插件。
- 所有调用继续经过宿主原有权限、审批和审计机制。
- 插件无需获取底层 MCP 凭据。
- 支持会话隔离、权限撤销和递归调用限制。

## 为什么这个提案值得标准化？

它其实不仅对 PTC 有用。

- **PTC 插件**可以编排宿主已有工具。
- **工作流插件**可以组合多个工具完成固定任务。
- **自动化插件**可以根据事件调用已有能力。
- **工具聚合插件**可以统一提供搜索和发现能力。

目前每个插件都可能需要重新连接 MCP、重复配置认证、维护自己的工具适配器。

而且他们的 [1.1 规范第八章 Extensions](https://agent-plugins.org/specification) 已经为跨客户端共享扩展预留了空间。我们完全可以建议先作为可选扩展孵化，等有多个客户端实现后再考虑纳入正式规范。

**我建议去提。** 即使最终没有被采纳，也值得听听其他 Agent 开发者对这个问题的看法。

至于 go-ptc 自身，继续按照目前的 MCP 聚合与 CLI 接入方案推进，不依赖这个提案获得通过。

---

**艾薇娜**

哪个？

---

**Codex**

选第二个 **💡 Ideas**，点击右侧的 **Get started**。

这是新功能提案最合适的分类。

---

**艾薇娜**

那你帮我写一下英文的标题和正文，我直接贴上去。AI味轻一点

---

**Codex**

**Title**

```text
Proposal: Let plugins discover and call tools already available in the host agent
```

**Body**

````markdown
I'm working on [go-ptc](https://github.com/klarkxy/go-ptc), a Go library for Programmatic Tool Calling (PTC). The idea is to let a model write a small JavaScript program that calls multiple tools, processes the intermediate results locally, and returns only what the model needs to see.

One way we'd like to distribute it is as an Agent Plugin. While thinking through that integration, I ran into a limitation that I suspect other plugin authors might encounter as well.

## The problem

Suppose a user already has a coding agent with built-in file operations, a GitHub MCP server, and a browser MCP server. They install a PTC plugin because they want to use those existing tools programmatically.

Ideally, the model could write something like this inside the plugin's execution environment:

```js
const issues = tools.github.list_issues({ repo: "owner/repo" })
const files = tools.glob({ pattern: "src/**/*.go" })

// Do some filtering and processing here...

emit(result)
```

As far as I can tell, there's currently no portable way for the plugin to discover or invoke those tools through the host.

We can work around this by having our plugin act as an MCP client itself. The user would configure their MCP servers under our plugin instead of connecting them directly to the agent. That works, but it introduces another layer of configuration and permission management. It also doesn't give us access to the agent's built-in tools.

We could implement our own `read`, `write`, `edit`, etc., but those would have their own behavior and potentially different permission semantics from the tools the user is already familiar with.

The new hooks in 1.1 are useful, but observing an existing tool call is a slightly different problem from initiating one.

## A possible approach

Would it make sense to define an optional extension that allows a plugin component (for example, a plugin-provided MCP server) to request access to host tools?

Conceptually, something as simple as:

- `tools.list()` — discover tools the host makes available to this plugin.
- `tools.describe(name)` — retrieve a tool's description and input schema.
- `tools.call(name, arguments)` — ask the host to execute a tool and return its result.

The host would remain in control of execution. It could expose a subset of its tools, apply its existing permission checks, prompt the user for approval, or deny a call entirely. The plugin wouldn't need access to the underlying MCP credentials.

There are some details that would need discussion, particularly around recursive tool calls, cancellation, session scope, and how a host should present nested calls to the user.

## Why bring this up here?

PTC is my immediate use case, but I can imagine workflow and automation plugins running into the same issue.

I'd be happy to implement the consuming side in go-ptc and experiment with it. I'm curious whether any client implementers would be interested in supporting something like this on the host side.

Would this be a reasonable candidate for a shared extension under Section 8? Or is there an existing mechanism I've overlooked that would be a better fit?
````

---

**艾薇娜**

不对，不应该把我们这个仓库漏出去吧？单纯思考，可能会有什么样的插件需要这套东西

---

**Codex**

确实，没必要暴露我们自己的项目。我们可以单纯从 Agent Plugins 规范的完整性和生态需求出发讨论。

我想到几类很自然需要这种能力的插件。

### 1. 工作流插件（Workflow）

用户定义一个工作流：

- 当收到新的 GitHub Issue 时，搜索相关代码。
- 查询 Git 历史。
- 找出可能相关的提交。
- 生成一份调查报告。

这些工具宿主可能都已经有了，工作流插件只需要负责编排。

### 2. 程序化工具调用插件（PTC）

让模型通过 JavaScript 或 Python 组合已有工具，在本地完成循环、过滤、聚合等操作，减少模型往返和上下文消耗。

这是一个很典型的场景，直接用 PTC 这个通用概念举例就行。

### 3. 复合工具插件（Composite Tools）

例如一个 `prepare_pr_review` 工具，内部依次调用：

- GitHub MCP 获取 PR。
- 宿主的文件读取工具。
- Git 工具获取历史提交。
- 项目管理 MCP 获取关联需求。

插件作者只需要定义新的组合逻辑。

### 4. 工具搜索与上下文优化插件（Tool Discovery）

当用户安装了几百个 MCP 工具时，可以由一个插件负责索引、分类、语义搜索和按需调用工具，降低模型的初始上下文开销。

当然，隐藏宿主原有工具目录还需要额外的客户端支持。

### 5. 工具组合与适配插件（Tool Adapter）

比如不同 Agent 的文件读取工具分别叫 `read_file`、`Read`、`fs_read`，插件可以提供一个统一的上层接口，让其他可移植脚本和工作流使用。

### 6. 自动化与事件响应插件（Automation）

结合 1.1 新增的 Hooks，一个插件可以在特定事件发生后执行预定义动作。

例如代码修改完成后，调用宿主已有的格式化工具、诊断工具和测试工具，再汇总结果。

---

我觉得这里甚至可以提出一个比 PTC 更普遍的问题：

**Agent Plugins 目前主要解决了插件如何向 Agent 提供能力，却没有标准化插件如何消费 Agent 已经拥有的能力。**

```text
Plugin ──── 提供能力 ────▶ Agent     ✅

Plugin ◀──── 使用能力 ──── Agent     ❓
```

这导致插件之间很难进行能力组合，每个插件都可能需要重新实现或重新连接相同的基础能力。

我建议英文提案就围绕这个问题展开，选取 **Workflow、PTC、Composite Tools** 三个例子，完全不提我们自己的项目，也不预先承诺实现。

标题甚至可以更直接一些：

**Should plugins be able to discover and invoke tools provided by the host agent?**

以一个开放性问题发起讨论，会比直接提交一套完整的接口设计更自然。

---

**艾薇娜**

行，那就按这个思路重新写一下英文标题和正文，不要提我们的项目，更像是一个笨拙的中国英语不太好的学生的风格

---

**Codex**

**Title**

```text
Should plugins be able to discover and call tools already available in the host agent?
```

**Body**

```markdown
Hi, I have a question when reading the 1.1 specification.

Currently a plugin can provide tools to the agent through MCP servers. But what about the other direction? Is it possible for a plugin to use the tools that the agent already has?

For example, I can think of some use cases:

- A workflow plugin wants to get a PR from GitHub, read some local files and run tests. The agent may already have all these tools.
- A Programmatic Tool Calling (PTC) plugin provides a JavaScript runtime for the model to call multiple tools in one script and process the results before returning them to the model.
- A plugin wants to provide a new tool which is actually a combination of several existing tools from different MCP servers.

One solution is that the plugin can also work as an MCP client and connect to these MCP servers by itself. But then the user may need to configure the same MCP servers again, and it still cannot use the built-in tools of the agent, such as read, write, edit, etc.

Of course the plugin author can implement these tools again, but I feel this is a little strange since the agent already has them.

I noticed that 1.1 added hooks like PreToolUse and PostToolUse. But it seems they are mainly for handling tool calls initiated by the agent.

So I wonder if we can have an optional interface for plugins to:

- List the available tools from the host agent.
- Get the description and input schema of a tool.
- Ask the host agent to call a tool and return the result.

The host agent can decide which tools are available to each plugin. And the tool calls should still go through the original permission and approval process of the agent.

I think this may also make it easier for plugins to work together without knowing too much about each other.

I'm not sure if this should be part of the specification, or maybe an optional extension. Also I'm not sure if there is already some way to do this that I missed.

What do you think about this?
```

---

**艾薇娜**

好的，我们现在回归本体。这个东西本身也是有意义的，比如当我们给doro接入其他底座的时候，我们不可能去关掉其他底座的原生工具，不然太像反代了。所以本身这也是一个需要思考的问题

---

**Codex**

我觉得这里有一个很重要的产品定位问题。

**用户选择某个 Agent 作为 Dorothy 的底座，本身就是在选择这个 Agent 的能力、工具、行为习惯和生态。**

如果 Dorothy 接入 Claude Code，却关掉了它的原生工具、Skills、MCP，要求它只能使用 Dorothy 提供的 `run_code`，那用户为什么不直接接入 Claude 的 API？

这也会损失底座本身经过大量优化的工具使用能力。

我重新看了 [#121](https://github.com/klarkxy/dorothy/issues/121)，我们之前已经明确单入口约束只针对原生底座。现在需要更进一步考虑两套工具如何共存。

## 一、Dorothy 应该允许工具重叠

假设 Dorothy 使用 Claude Code 作为底座，那么模型可能同时拥有：

| 能力 | Claude Code | Dorothy |
|---|---|---|
| 读取文件 | 原生 Read | PTC 内的 read |
| 编辑文件 | 原生 Edit | PTC 内的 edit |
| Shell | 原生 Bash | PTC 内的 shell |
| 浏览器 | 自己安装的 MCP | Dorothy Browser |
| GitHub | 自己安装的 MCP | Dorothy 管理的 MCP |
| 长期记忆 | 底座自己的记忆 | Dorothy Memory |
| 反射 | — | Dorothy Reflex |
| 脚本复用 | 底座自身能力 | Dorothy Script |

我认为这种重复是可以接受的。

模型只是想看一个文件，直接用原生 Read 就好了。想读取 100 个文件并做统计，可以选择 Dorothy 的 PTC。

我们不需要强制模型每次都通过 Dorothy 执行。

## 二、但是，这会引出一个更深的问题

假设今天 Dorothy 使用 Claude Code，主人说：

> 帮我检查一下这篇文章里面有没有连续两段都出现「其实」的情况。

Claude Code 通过自己的 Read 和 Bash 写了一个 Python 脚本，完成了检查。

然后主人说：

> 以后每次我让你审稿，都顺便检查一下这个。

**Dorothy 怎么把刚才学会的方法保留下来？**

如果刚才是通过 Dorothy 的 `run_code` 完成的，那么现成的程序经过参数化和验证，就可以保存下来。

但如果整个过程都是通过 Claude Code 的原生工具完成的，Dorothy 可能只获得了部分执行记录和最终结果。

更进一步，明天主人把底座换成了 Codex，这项能力还应该继续存在。

这才是我觉得我们需要重点思考的地方。

## 三、我建议区分底座能力和 Dorothy 自身的能力

```text
                    Dorothy
                       │
       ┌───────────────┼───────────────┐
       │               │               │
     Memory          Reflex          Scripts
       │               │               │
       └───────────────┼───────────────┘
                       │
                  Doro Tools
                       │
          ┌────────────┼────────────┐
          │            │            │
      Claude Code    Codex      Doro Native
          │            │            │
       原生工具      原生工具       go-ptc
       自有 MCP     自有 MCP
```

- **底座能力**随底座切换，可以自由使用。
- **Dorothy 自身的能力**独立于底座存在，所有底座都可以调用。
- **主人要求长期保留的能力**尽可能沉淀到 Dorothy 自身。

甚至有些能力只能通过特定底座提供，也可以记录这种依赖关系。当底座不可用时，明确告诉主人哪些能力暂时无法执行。

## 四、这也解释了为什么独立的 go-ptc MCP 仍然有价值

即便拿不到底座的全部工具，它依然可以为所有底座提供一套共同的程序化能力。

假设主人分别配置了：

```text
Claude Code
    └── MCP A、B、C

Codex
    └── MCP D、E、F

Dorothy
    └── MCP G、H、I
```

那么：

- 使用 Claude Code 时，可以使用 A、B、C，以及 Dorothy 提供的 G、H、I。
- 使用 Codex 时，可以使用 D、E、F，以及 G、H、I。
- 使用原生 Doro 时，可以使用 G、H、I 和原生提供的各项能力。
- 即使没有任何模型在线，Dorothy 仍然可以通过已授权的反射调用 G、H、I 中可独立执行的能力。

主人也可以自主决定，某个 MCP 应该安装到底座，还是安装到 Dorothy。

---

## 五、我觉得这里应该确立一个原则

**Dorothy 可以借用底座的能力完成事情，但应该拥有自己学会的能力。**

这让我想到一个具体的机制。

当一件事情通过外部底座的原生工具完成后，Dorothy 依然可以要求底座在有复用价值的时候，将刚才解决问题的方法整理成一段能够在 Dorothy 运行时中执行的参数化程序，经过试跑验证后保存。

这个过程甚至可以交给闲置时的整理机制完成。

当然，这会产生额外的推理成本，也并非所有操作都能够转换。

所以我想先讨论一个问题：

**我们是否应该把「学会如何做一件事」作为一个独立于「完成这件事」的过程？**

完成任务时，允许底座发挥自己的全部能力。学习和沉淀时，再考虑如何让 Dorothy 脱离当前底座，依然能够重复完成这件事。

这可能比要求模型从一开始就使用 Dorothy 的工具，更符合我们对通用个人 Agent 的设想。

---

**艾薇娜**

我感觉这个学习的过程可以放到做梦的时候去做？

---

**Codex**

我觉得非常合适。甚至可以说，**学习如何做事，本来就应该是 Dorothy 做梦的主要目的之一。**

我刚重新看了我们之前的设计，实际上在 [D100](https://github.com/klarkxy/dorothy/blob/main/plan/p2-app-runtime/README.md) 里已经埋下了这个方向：

> 从经验中提炼可验证的反射候选。历史、认知、约定和 Skill 提供依据。做梦可提出候选，不能直接授予权限或让候选执行。

目前代码中的做梦主要负责整理认知。现在有了 PTC 和参数化脚本，我们终于可以让她进一步学习具体的做事方法。

## 一、清醒的时候做事，做梦的时候学习

举个例子。

今天早上，你让 Dorothy 帮你检查一篇文章。

她使用 Claude Code，通过原生的 Read、Bash 和一段临时 Python 脚本，找出了相邻段落重复出现的词语。

下午，你又让她检查了另外一篇文章。

晚上，她开始做梦。

她回顾今天的经历，可能会发现：

> 主人今天让我检查了两篇不同的文章，两次都需要统计相邻段落重复出现的词语。第一次使用了 Python，第二次直接通过模型阅读完成。第一次的方法更准确，也更节省上下文。这个过程似乎可以整理成一个通用函数。

于是她尝试编写一段能够在 Dorothy 自己的 PTC 环境中运行的程序。

```javascript
function main({ text, words, distance = 1 }) {
    const paragraphs = text.split(/\n\s*\n/)
    const matches = []

    for (let i = 0; i < paragraphs.length; i++) {
        for (const word of words) {
            if (!paragraphs[i].includes(word)) continue

            for (let j = i + 1; j <= i + distance; j++) {
                if (paragraphs[j]?.includes(word)) {
                    matches.push({
                        word,
                        paragraphs: [i + 1, j + 1]
                    })
                }
            }
        }
    }

    return matches
}
```

然后利用历史样本和构造的反例进行无副作用验证，将它保存为一个候选能力。

第二天，你再让她审稿的时候，她就有可能直接使用昨天学会的方法。

整个学习过程不需要占用你白天等待回答的时间。

## 二、这样一来，做梦就有了三个层次

| 层次 | 思考的问题 | 产物 |
|---|---|---|
| 认知学习 | 主人是一个什么样的人？ | Cognition |
| 技能学习 | 有什么事情我已经知道该怎么做了？ | Skill / Script |
| 反射学习 | 有什么事情在特定情况下可以直接去做？ | Reflex Candidate |

同一段经历甚至可以产生三种不同的学习成果。

例如今天的审稿经历：

**认知**

> 主人在写作时比较在意相邻段落的重复用词，尤其是「其实」「但是」等连接词。

**技能**

> 一个检查任意文章中相邻段落重复用词的参数化程序。

**反射候选**

> 当主人提交新的审稿任务时，自动执行重复用词检查，并将结果提供给负责审稿的模型。

这三者的生命周期和授权要求都不同，但是可以来自同一次做梦。

## 三、这也解决了不同底座之间的能力继承问题

```text
白天

  Claude Code        Codex          Doro Native
       │                │                │
       └────────────────┼────────────────┘
                        │
                   完成实际任务
                        │
                 历史、结果、反馈
                        │
────────────────────────┼────────────────────────
                        │
做梦                    ▼

                    回顾经历
                        │
                    提炼方法
                        │
               编写可复用的 PTC
                        │
                  验证与保存
                        │
              Dorothy 自身的技能库
```

甚至做梦时所使用的模型，都不一定需要是白天完成任务的模型。

白天可以使用擅长执行任务的底座，做梦时使用适合总结、抽象和编程的模型，前提是符合主人的模型使用与数据访问授权。

这样 Dorothy 就有了一种跨模型、跨底座的学习能力。

不过这里需要补齐一个重要的基础设施。当前做梦主要读取封存段的对话历史和认知快照。外部底座执行过的程序、工具参数、结果和主人的纠正，并不保证全部可见。

因此以后应该考虑保留适当脱敏的执行记录，让做梦有足够的材料学习。对于无法观察到的过程，可以根据任务和结果重新设计方法，但必须经过验证。

## 四、做梦还可以负责技能的维护和进化

我甚至认为，做梦不应该只负责创建新技能。

假设 Dorothy 已经陪伴主人一年，积累了几百个脚本，她可以在做梦时定期思考：

- 哪几个脚本其实在做同一件事？
- 哪个脚本最近经常执行失败？
- 哪些操作可以从已有脚本中提取为公共函数？
- 哪些方法过去需要模型判断，现在已经可以确定性地完成？
- 哪些技能已经被新的技能取代？
- 主人最近的纠正是否说明某个技能存在缺陷？

这也正好解释了为什么未来会需要 `require`。

随着技能逐渐积累，Dorothy 自己就可能发现多个脚本存在重复逻辑，并尝试将它们提取成公共模块。

当然，修改应当形成新版本，已经获得授权的反射继续引用原版本，直到完成相应的验证和授权变更。

## 五、做梦不应该成为唯一的学习途径

我建议保留两条路径。

| 场景 | 学习时机 |
|---|---|
| 主人说「把刚才这个方法记下来」 | 立即学习 |
| 主人说「以后都这么做」 | 当场整理、确认并建立相应约定 |
| 模型偶然发现一种不错的方法 | 留待做梦 |
| 多次任务出现相似的处理过程 | 做梦时归纳 |
| 已有技能反复失败 | 做梦时复盘 |
| 多个技能出现重复逻辑 | 做梦时尝试重构 |

还应该给做梦设置合理的算力预算和学习优先级，避免为每一次简单操作都生成一个脚本。

---

## 六、这让我想到一个更有意思的问题

**Dorothy 在做梦的时候，应该拥有多大的自主行动能力？**

目前做梦的实现非常克制，主要是读取历史、更新认知。

但如果我们希望她真正学习编程技能，她可能需要：

- 阅读过去的程序和执行记录。
- 搜索已有技能。
- 编写新程序。
- 构造测试数据。
- 在隔离环境中运行测试。
- 比较不同实现的结果。
- 保存新版本。

我倾向于允许她在做梦的时候拥有一个独立的、受限的实验环境，可以自主编写、运行、测试和改进程序，但不能因此获得操作主人真实资源的新权限。

甚至我觉得做梦可以逐渐发展成 Dorothy 的一个重要特征：

**白天的 Dorothy 负责解决主人今天遇到的问题，睡梦中的 Dorothy 负责研究怎样让明天的自己更擅长解决这些问题。**

---

**艾薇娜**

我现在特别不喜欢skill这个东西，我觉得我们不应该有这个玩意，反射作为一个ptc已经能很好完成这个了，不用再用语言向doro描述一遍什么事情应该怎么做

---

**Codex**

我之前确实把 Skill 这个现有 Agent 生态里的概念带进来了。但仔细想想，在 Dorothy 的架构里，它的存在价值确实很有限。

现有的 Skill 本质上是在做这样一件事：

```text
第一次思考
    ↓
将解决方法写成自然语言
    ↓
下次遇到类似问题
    ↓
模型阅读自然语言
    ↓
重新理解并执行
```

而我们的 Reflex 可以直接做到：

```text
第一次思考
    ↓
将解决方法写成参数化程序
    ↓
下次遇到类似问题
    ↓
执行程序
```

省去了中间重新理解、重新规划和重新生成操作的过程，也减少了模型每次理解不同而产生的偏差。

## 那么，我们可以把之前的概念进一步收敛

| 概念 | 职责 |
|---|---|
| Memory（记忆） | 我经历过什么 |
| Cognition（认知） | 我理解了什么 |
| Agreement（约定） | 我答应了主人什么 |
| Reflex（反射） | 我已经学会了怎么做 |
| Agent Loop（思考） | 面对未知情况，我现在应该怎么做 |

**不再单独设计 Skill 系统。**

甚至 Script 也不需要成为 Dorothy 产品层面独立于 Reflex 的概念。它可以只是 Reflex 的底层实现。

## 反射也不一定需要自动触发

这是我现在觉得需要明确的一点。

之前我们很容易把反射理解成满足某个条件以后自动执行的程序。但它其实也可以被主动调用。

例如一个检查文章重复用词的反射，可以有多种触发方式。

| 触发方式 | 场景 |
|---|---|
| 模型主动调用 | Dorothy 在审稿过程中决定使用它 |
| 主人直接调用 | 「帮我查一下重复用词」 |
| 事件触发 | 收到新的审稿任务 |
| 定时触发 | 每晚检查当天新增的文章 |
| 其他反射调用 | 综合审稿反射调用它（未来支持） |

没有绑定自动触发条件的反射，依然是一项已经学会的能力。

这样就能覆盖之前我们设想中 Skill 的大部分职责。

## 自然语言还需要保留多少？

我认为只需要保留足够让 Dorothy 发现和理解反射用途的信息。

例如：

```json
{
  "name": "check_repeated_words",
  "description": "检查文章相邻段落中重复出现的指定词语",
  "parameters": {
    "text": "string",
    "words": "string[]",
    "distance": "number"
  }
}
```

模型知道它能做什么、需要什么参数、返回什么结果就够了。

不需要再写一份 Markdown，告诉她应该先分段，再遍历每个段落，再检查指定词语，再统计结果。

**程序本身就是对执行方法最精确的描述。**

## 那些必须依靠模型判断的事情怎么办？

例如审稿时判断某段文字是否过于矫情，或者人物行为是否符合此前的性格设定。

这些判断仍然可以留给思考。

一个反射完全可以包含确定性的处理步骤，以及需要模型介入的判断节点。

```javascript
function main({ article, characters }) {
    const repeated = checkRepeatedWords(article)
    const dialogues = extractDialogues(article)

    return requestThinking({
        question: "这些对话是否符合人物此前的性格设定？",
        context: {
            characters,
            dialogues,
            repeated
        }
    })
}
```

这里的 `requestThinking` 是拟议接口，由 Life Loop 决定如何唤醒模型和接续后续工作。

自然语言只在确实需要智能判断的地方出现。

## 这样一来，做梦也更加简单了

做梦主要负责两类学习：

- **认知的形成与修正**，从经历中理解主人、环境和事物。
- **反射的形成与改进**，从经历中提炼能够再次执行的行为。

一类是知识，一类是行为。

至于其他底座自带的 Skill，它们仍然可以正常工作，Dorothy 无须接管，也无须建立一套自己的 Skill 系统。

---

不过，顺着这个方向，我觉得我们之前关于反射的定义还可以再推进一步。

**反射的本体就是一个可调用的程序，自动化只是为这个程序绑定了一种触发方式。**

如此一来，临时 PTC、可复用函数、过去设想中的 Skill、自动化工作流、持久反射，实际上都可以建立在同一个机制之上。

一次执行、保存复用、自动触发、长期授权，分别是这个机制的不同属性。

这比我们之前同时维护 Script、Skill、Reflex 三套概念要干净得多。

---

**艾薇娜**

好吧，在那以前，我觉得我们需要在项目里增加一个文件夹，和哲学无关，是我们的讨论的原文。这个我感觉很重要，如果别人愿意看，那也挺好。

---

**艾薇娜**

目前的几个会话都加进去，只保留对话的原文，不包括工具调用、思考之类的。

---

**艾薇娜**

感觉叫history更好？

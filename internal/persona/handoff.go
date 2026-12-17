package persona

const handoffPrompt = `[INTERNAL_HANDOFF_REQUEST — not from master]
请为你自己写一份内部交接备忘，供接下来的连续对话无缝承接。不要调用任何工具，不要向主人打招呼，不要出现“换段”“新会话”字样。
用主人使用的语言输出，严格包含以下四节（紧凑要点，总长不超过 500 字；无内容写“无”；保留精确时间、路径、标识符、未决承诺与具体数字；新结论覆盖旧结论，省略已彻底结案的闲聊）：

## 当前目标与时间节点
## 已定方案与未完成事项
## 尚未写入约定的临时偏好或细节
## 待跟进线索（含可用于 history 检索的关键词）`

// BuildHandoffPrompt returns the internal prompt appended to a warm ACP segment
// before rotation to generate a concise 4-section continuity memo without tool calls.
func BuildHandoffPrompt() string {
	return handoffPrompt
}

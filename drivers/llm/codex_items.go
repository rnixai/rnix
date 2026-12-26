package llm

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
)

// codexItems turns codex thread items into driver events.
type codexItems struct {
	started  map[string]bool // items whose "started" event was sent
	todo     string          // last to-do list reported
	todoSeen int
}

// events returns the driver events for one item.started, item.updated or
// item.completed line.
func (c *codexItems) events(phase string, item *codexItem) []StreamEvent {
	done := phase == "item.completed"
	switch item.Type {
	case "agent_message":
		if !done {
			return nil
		}
		// subtype 标记消息级 content：kernel 据此落 events.jsonl，
		// 而 API driver 的 token 级 content delta 仅刷 heartbeat。
		return []StreamEvent{{Type: "content", Content: item.Text, Data: map[string]any{"subtype": "agent_message"}}}
	case "reasoning":
		if !done {
			return nil
		}
		return []StreamEvent{{Type: "thinking", Content: item.Text}}
	case "command_execution":
		return c.toolCall(phase, item, map[string]any{"tool": "shell", "command": item.Command}, item.AggregatedOutput)
	case "collab_tool_call":
		// multi_agent_v2 协作工具（wait/spawn_agent/close_agent/...）。
		// 作为 tool_call 接入使子代理编排在 steps/events 可见，且
		// started 帧刷新 kernel heartbeat，避免长 wait 期间的 STALL
		// 误报（调查 codex-cli-observability-parity R2/R3）。
		tool := item.Tool
		if tool == "" {
			tool = "collab"
		}
		return c.toolCall(phase, item, map[string]any{"tool": tool}, item.Status)
	case "file_change":
		args := map[string]any{"changes": item.Changes}
		if len(item.Changes) > 0 {
			args["file_path"] = item.Changes[0].Path
		}
		return c.toolCall(phase, item, map[string]any{"tool": "file_change", "args": jsonText(args)}, item.Status)
	case "mcp_tool_call":
		args := string(item.Arguments)
		if args == "" || args == "null" {
			args = "{}"
		}
		return c.toolCall(phase, item,
			map[string]any{"tool": "mcp__" + item.Server + "__" + item.Tool, "args": args}, codexMCPResult(item))
	case "web_search":
		// The query is only known once the search is over.
		if !done && item.Query == "" {
			return nil
		}
		args := map[string]any{"query": item.Query}
		if len(item.Action) > 0 {
			args["action"] = item.Action
		}
		return c.toolCall(phase, item, map[string]any{"tool": "web_search", "args": jsonText(args)}, "")
	case "todo_list":
		// One item stands for the list during the whole turn and is completed
		// when the turn ends, so every new state becomes a call of its own.
		if string(item.Items) == c.todo {
			return nil
		}
		c.todo = string(item.Items)
		c.todoSeen++
		state := *item
		state.ID = fmt.Sprintf("%s#%d", item.ID, c.todoSeen)
		return c.toolCall("item.completed", &state,
			map[string]any{"tool": "todo_list", "args": jsonText(map[string]any{"items": item.Items})}, "")
	}
	if !done {
		return nil
	}
	// 未知 item 类型不再静默丢弃：以通用 "item" 事件透传，
	// kernel 落 events.jsonl 留痕（如 error item 承载的
	// multi_agent_v2 警告此前完全不可见）。
	data := map[string]any{
		"item_type": item.Type,
		"call_id":   item.ID,
	}
	if item.Text != "" {
		data["text"] = item.Text
	}
	if item.Message != "" {
		data["message"] = item.Message
	}
	return []StreamEvent{{Type: "item", Content: item.Type, Data: data}}
}

// toolCall reports an item as a tool call. Some items only come as completed;
// they get their "started" event first, because the kernel records a step from
// the pair.
func (c *codexItems) toolCall(phase string, item *codexItem, call map[string]any, result string) []StreamEvent {
	var out []StreamEvent
	event := func(subtype string) map[string]any {
		data := map[string]any{"call_id": item.ID, "subtype": subtype}
		maps.Copy(data, call)
		out = append(out, StreamEvent{Type: "tool_call", Content: subtype, Data: data})
		return data
	}
	if !c.started[item.ID] {
		c.started[item.ID] = true
		event("started")
	}
	if phase == "item.completed" {
		delete(c.started, item.ID)
		// "result" 键对齐 kernel 的回填白名单（observe.go completed
		// 分支读 result/tool_result）。
		data := event("completed")
		data["result"] = result
		if item.ExitCode != nil {
			data["exit_code"] = *item.ExitCode
		}
	}
	return out
}

// codexMCPResult returns the text of an MCP result, or the error message.
func codexMCPResult(item *codexItem) string {
	if item.Error != nil && item.Error.Message != "" {
		return "error: " + item.Error.Message
	}
	if item.Result == nil {
		return item.Status
	}
	var parts []string
	for _, block := range item.Result.Content {
		if text, ok := block["text"].(string); ok {
			parts = append(parts, text)
		} else {
			parts = append(parts, jsonText(block))
		}
	}
	if sc := string(item.Result.StructuredContent); len(parts) == 0 && sc != "" && sc != "null" {
		parts = append(parts, sc)
	}
	return strings.Join(parts, "\n")
}

func jsonText(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(data)
}

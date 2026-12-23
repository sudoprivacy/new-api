// sudoapi: Measure Claude response timing from model content.

package claude

import "github.com/tidwall/gjson"

func claudeFrameHasModelContent(data string) bool {
	frame := gjson.Parse(data)
	switch frame.Get("type").Str {
	case "content_block_start":
		block := frame.Get("content_block")
		switch block.Get("type").Str {
		case "text":
			return block.Get("text").Str != ""
		case "thinking":
			return block.Get("thinking").Str != ""
		case "redacted_thinking":
			return block.Get("data").Str != ""
		case "tool_use", "server_tool_use":
			return block.Get("id").Str != "" && block.Get("name").Str != ""
		}
	case "content_block_delta":
		delta := frame.Get("delta")
		switch delta.Get("type").Str {
		case "text_delta":
			return delta.Get("text").Str != ""
		case "thinking_delta":
			return delta.Get("thinking").Str != ""
		case "input_json_delta":
			return delta.Get("partial_json").Str != ""
		}
	}
	return false
}

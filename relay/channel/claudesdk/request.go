// sudoapi: Claude SDK channel compatibility.

package claudesdk

import (
	"encoding/json"
	"errors"
	"io"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
)

// Keep unknown fields and large integers in tool schemas and inputs intact.
type object = map[string]json.RawMessage

func prepareMessages(c *gin.Context, info *relaycommon.RelayInfo, body io.Reader) ([]byte, error) {
	var request object
	if err := common.DecodeJson(body, &request); err != nil {
		return nil, err
	}
	delete(request, "temperature")
	delete(request, "top_p")
	delete(request, "top_k")
	delete(request, "context_management")

	if raw := request["thinking"]; common.GetJsonType(raw) == "object" {
		var thinking object
		if err := common.Unmarshal(raw, &thinking); err != nil {
			return nil, err
		}
		if common.JsonRawMessageToString(thinking["type"]) != "disabled" {
			thinking["display"] = json.RawMessage(`"summarized"`)
			encoded, err := common.Marshal(thinking)
			if err != nil {
				return nil, err
			}
			request["thinking"] = encoded
		}
	}

	var toolNames []string
	if raw := request["tools"]; common.GetJsonType(raw) == "array" {
		var tools []object
		if err := common.Unmarshal(raw, &tools); err != nil {
			return nil, err
		}
		for _, tool := range tools {
			delete(tool, "eager_input_streaming")
			delete(tool, "cache_control")
			toolNames = append(toolNames, common.JsonRawMessageToString(tool["name"]))
		}
		encoded, err := common.Marshal(tools)
		if err != nil {
			return nil, err
		}
		request["tools"] = encoded
	}

	var messages []json.RawMessage
	if err := common.Unmarshal(request["messages"], &messages); err != nil {
		return nil, err
	}
	kept := messages[:0]
	var moved []object
	for _, message := range messages {
		if gjson.GetBytes(message, "role").String() != "system" {
			kept = append(kept, message)
			continue
		}
		content := gjson.GetBytes(message, "content")
		blocks, err := systemBlocks(json.RawMessage(content.Raw))
		if err != nil {
			return nil, err
		}
		for _, block := range blocks {
			delete(block, "cache_control")
		}
		moved = append(moved, blocks...)
	}
	if len(kept) == 0 {
		return nil, errors.New("Claude SDK requires at least one non-system message")
	}
	if len(kept) != len(messages) {
		system, err := systemBlocks(request["system"])
		if err != nil {
			return nil, err
		}
		request["system"], err = common.Marshal(append(system, moved...))
		if err != nil {
			return nil, err
		}
		request["messages"], err = common.Marshal(kept)
		if err != nil {
			return nil, err
		}
	}
	metadata, err := service.ClaudeSDKMetadata(c, info, request["metadata"], toolNames, kept[0], len(kept) == 1)
	if err != nil {
		return nil, err
	}
	request["metadata"] = metadata
	return common.Marshal(request)
}

func systemBlocks(raw json.RawMessage) ([]object, error) {
	if len(raw) == 0 || common.GetJsonType(raw) == "null" {
		return nil, nil
	}
	if common.GetJsonType(raw) == "string" {
		return []object{{"type": json.RawMessage(`"text"`), "text": raw}}, nil
	}
	var blocks []object
	if err := common.Unmarshal(raw, &blocks); err != nil {
		return nil, errors.New("system content must be a string or an array of blocks")
	}
	return blocks, nil
}

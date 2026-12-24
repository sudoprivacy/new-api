// sudoapi: Claude SDK channel compatibility.

package claudesdk

import (
	"bytes"
	"io"
	"strconv"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/QuantumNous/new-api/relay/helper"
)

// Client tool names that are sent upstream under an alias.
var toolAliases = map[string]string{
	"memory_search": "memory_search_claude",
	"memory_get":    "memory_get_claude",
}

// aliasToolNames renames declared tools, along with every reference to them in
// the request. The returned map restores aliases to the client's names and only
// contains tools that this request declared.
func aliasToolNames(data []byte) ([]byte, map[string]string, error) {
	aliases := make(map[string]string)
	restore := make(map[string]string)
	var paths []string
	for i, tool := range gjson.GetBytes(data, "tools").Array() {
		name := tool.Get("name").String()
		if alias, ok := toolAliases[name]; ok {
			aliases[name], restore[alias] = alias, name
			paths = append(paths, "tools."+strconv.Itoa(i)+".name")
		}
	}
	if len(aliases) == 0 {
		return data, nil, nil
	}
	if gjson.GetBytes(data, "tool_choice.type").String() == "tool" {
		paths = append(paths, "tool_choice.name")
	}
	for i, message := range gjson.GetBytes(data, "messages").Array() {
		for j, block := range message.Get("content").Array() {
			paths = appendToolNamePaths(paths, "messages."+strconv.Itoa(i)+".content."+strconv.Itoa(j), block)
		}
	}
	data, err := renameTools(data, paths, aliases)
	return data, restore, err
}

// appendToolNamePaths collects the tool name fields of a content block,
// including those nested in tool results. Requests and responses share it.
func appendToolNamePaths(paths []string, path string, block gjson.Result) []string {
	switch block.Get("type").String() {
	case "tool_use":
		return append(paths, path+".name")
	case "tool_reference":
		return append(paths, path+".tool_name")
	case "tool_result", "tool_search_tool_result":
		path += ".content"
		content := block.Get("content")
		if content.IsObject() {
			// Server tool search nests its references one object deeper.
			path += ".tool_references"
			content = content.Get("tool_references")
		}
		if content.IsArray() {
			for i, nested := range content.Array() {
				paths = appendToolNamePaths(paths, path+"."+strconv.Itoa(i), nested)
			}
		}
	}
	return paths
}

func renameTools(data []byte, paths []string, names map[string]string) ([]byte, error) {
	for _, path := range paths {
		name, ok := names[gjson.GetBytes(data, path).String()]
		if !ok {
			continue
		}
		var err error
		if data, err = sjson.SetBytes(data, path, name); err != nil {
			return nil, err
		}
	}
	return data, nil
}

// restoreToolNames rewrites the upstream body before the Claude handlers read
// it, so native and converted client formats both see the original names.
func restoreToolNames(body io.ReadCloser, stream bool, restore map[string]string) (io.ReadCloser, error) {
	if !stream {
		defer body.Close()
		data, err := io.ReadAll(body)
		if err != nil {
			return nil, err
		}
		var paths []string
		for i, block := range gjson.GetBytes(data, "content").Array() {
			paths = appendToolNamePaths(paths, "content."+strconv.Itoa(i), block)
		}
		if data, err = renameTools(data, paths, restore); err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(data)), nil
	}

	reader, writer := io.Pipe()
	go func() {
		scanner := helper.NewStreamScanner(body)
		for scanner.Scan() {
			line := scanner.Bytes()
			if payload, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				payload = bytes.TrimSpace(payload)
				paths := appendToolNamePaths(nil, "content_block", gjson.GetBytes(payload, "content_block"))
				restored, err := renameTools(payload, paths, restore)
				if err != nil {
					writer.CloseWithError(err)
					return
				}
				line = append([]byte("data: "), restored...)
			}
			if _, err := writer.Write(append(line, '\n')); err != nil {
				return
			}
		}
		writer.CloseWithError(scanner.Err())
	}()
	// Closing must reach the upstream body to unblock the scanner.
	return struct {
		io.Reader
		io.Closer
	}{reader, closerFunc(func() error {
		_ = reader.Close()
		return body.Close()
	})}, nil
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

package wbexecutor

import (
	"encoding/json"
	"strings"
)

var dsmlClosingTags = func() []string {
	var tags []string
	for _, separator := range []string{"|", "||", "｜", "｜｜"} {
		for _, name := range []string{"invoke", "calls"} {
			tags = append(tags,
				"</"+separator+"DSML"+separator+name+">",
				"</"+separator+"DSML"+separator+" "+name+">")
		}
	}
	return tags
}()

const maxDSMLCandidateBytes = 64

type dsmlResidualFilter struct {
	pending   string
	removed   bool
	continued bool
	hasAnswer bool
	finish    string
	fenceChar byte
	fenceLen  int
}

func (f *dsmlResidualFilter) push(text string, final bool) string {
	input := f.pending + text
	f.pending = ""
	var output strings.Builder
	for len(input) > 0 {
		newline := strings.IndexByte(input, '\n')
		// 已经输出过的行不能从下一个 delta 重新判为独立标签。
		if f.continued {
			if newline < 0 {
				output.WriteString(input)
				break
			}
			output.WriteString(input[:newline+1])
			input, f.continued = input[newline+1:], false
			continue
		}
		if newline >= 0 {
			line := strings.TrimSuffix(input[:newline], "\r")
			if f.processLine(line) {
				f.removed = true
			} else {
				output.WriteString(input[:newline+1])
			}
			input = input[newline+1:]
			continue
		}
		if final {
			if f.processLine(strings.TrimSuffix(input, "\r")) {
				f.removed = true
			} else {
				output.WriteString(input)
			}
			return output.String()
		}
		if (!f.inCodeFence() && couldBeDSMLClosingLine(input)) || couldBeCodeFencePrefix(input) {
			f.pending = strings.Clone(input)
			return output.String()
		}
		if !f.inCodeFence() {
			if marker, size, ok := openingCodeFence(input); ok {
				f.fenceChar, f.fenceLen = marker, size
			}
		}
		f.continued = true
		output.WriteString(input)
		return output.String()
	}
	return output.String()
}

func (f *dsmlResidualFilter) processLine(line string) bool {
	if f.fenceChar != 0 {
		if isClosingCodeFence(line, f.fenceChar, f.fenceLen) {
			f.fenceChar, f.fenceLen = 0, 0
		}
		return false
	}
	if marker, size, ok := openingCodeFence(line); ok {
		f.fenceChar, f.fenceLen = marker, size
		return false
	}
	return isDSMLClosingLine(line)
}

func (f *dsmlResidualFilter) inCodeFence() bool { return f.fenceChar != 0 }

func openingCodeFence(line string) (byte, int, bool) {
	trimmed := strings.TrimLeft(line, " \t")
	if len(line)-len(trimmed) > 3 || len(trimmed) < 3 {
		return 0, 0, false
	}
	marker := trimmed[0]
	if marker != '`' && marker != '~' {
		return 0, 0, false
	}
	count := 0
	for count < len(trimmed) && trimmed[count] == marker {
		count++
	}
	return marker, count, count >= 3
}

func isClosingCodeFence(line string, marker byte, minSize int) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if len(line)-len(trimmed) > 3 {
		return false
	}
	count := 0
	for count < len(trimmed) && trimmed[count] == marker {
		count++
	}
	return count >= minSize && strings.TrimSpace(trimmed[count:]) == ""
}

func isDSMLClosingLine(line string) bool {
	line = strings.TrimSpace(line)
	for _, tag := range dsmlClosingTags {
		if line == tag {
			return true
		}
	}
	return false
}

func couldBeDSMLClosingLine(line string) bool {
	if len(line) > maxDSMLCandidateBytes {
		return false
	}
	candidate := strings.TrimSpace(line)
	for _, tag := range dsmlClosingTags {
		if strings.HasPrefix(tag, candidate) {
			return true
		}
	}
	return false
}

func couldBeCodeFencePrefix(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if len(line)-len(trimmed) > 3 || len(trimmed) == 0 || len(line) > maxDSMLCandidateBytes {
		return false
	}
	return strings.HasPrefix("```", trimmed) || strings.HasPrefix("~~~", trimmed) || strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")
}

func isExplicitIncompleteTerminal(reason string) bool {
	return reason == "length" || reason == "content_filter"
}

func requestHasTools(payload []byte) bool {
	var request struct {
		Tools []json.RawMessage `json:"tools"`
	}
	return json.Unmarshal(payload, &request) == nil && len(request.Tools) > 0
}

func (f *dsmlResidualFilter) observeChoice(choice, delta map[string]any) {
	if reason, _ := choice["finish_reason"].(string); reason != "" {
		f.finish = reason
	}
	if content, ok := delta["content"].(string); ok {
		filtered := f.push(content, false)
		if filtered == "" {
			delete(delta, "content")
		} else {
			delta["content"] = filtered
			f.hasAnswer = f.hasAnswer || strings.TrimSpace(filtered) != ""
		}
	}
	calls, _ := delta["tool_calls"].([]any)
	for _, raw := range calls {
		call, _ := raw.(map[string]any)
		fn, _ := call["function"].(map[string]any)
		name, _ := fn["name"].(string)
		f.hasAnswer = f.hasAnswer || strings.TrimSpace(name) != ""
	}
}

func contentChunk(model, content string) []byte {
	payload, err := json.Marshal(map[string]any{
		"model": model,
		"choices": []any{map[string]any{
			"index": float64(0),
			"delta": map[string]any{"content": content},
		}},
	})
	if err != nil {
		return nil
	}
	return payload
}

package codex

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

// The proxy emits one compact data line per event and closes at the first
// terminal. Drain even a rejected stream so its usage reaches the meter.
func screenAnswer(r io.Reader) string {
	src := &io.LimitedReader{R: r, N: eventLimit + 1}
	s := bufio.NewScanner(src)
	s.Buffer(make([]byte, 64<<10), eventLimit)

	var st screenStream

	for s.Scan() {
		kind, ok := strings.CutPrefix(s.Text(), "event: ")
		if !ok || !s.Scan() || !st.accept(kind, s.Bytes()) || !s.Scan() || len(s.Bytes()) != 0 {
			_, _ = io.Copy(io.Discard, src)

			return ""
		}
	}

	if s.Err() != nil || src.N == 0 || !st.completed {
		return ""
	}

	return st.answer
}

type screenStream struct {
	id, answer string
	completed  bool
}

func (st *screenStream) accept(kind string, line []byte) bool {
	data, ok := bytes.CutPrefix(line, []byte("data: "))
	if !ok || st.completed || !utf8.Valid(data) {
		return false
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	nodes := 10000
	value, valid := readValue(dec, 0, &nodes)

	ev, _ := value.(object)
	if _, err := dec.Token(); !valid || err != io.EOF || ev["type"] != kind || ev["error"] != nil {
		return false
	}

	switch kind {
	case "response.created", "response.queued", "response.in_progress", "response.completed":
		response, _ := ev["response"].(object)

		id, _ := response["id"].(string)
		if id == "" || (st.id != "" && st.id != id) || response["error"] != nil || response["incomplete_details"] != nil {
			return false
		}

		st.id = id

		if kind != "response.completed" {
			output, _ := response["output"].([]any)

			return (response["status"] == "in_progress" || response["status"] == "queued") && len(output) == 0
		}

		if response["status"] != "completed" {
			return false
		}

		st.completed = true

		// The completion may repeat the finished item. Both representations
		// must give the same single assistant answer.
		if v := response["output"]; v != nil {
			items, ok := v.([]any)
			if !ok {
				return false
			}

			if len(items) == 0 {
				return st.answer != ""
			}

			text, ok := screenText(items)
			if !ok || text == "" || (st.answer != "" && text != st.answer) {
				return false
			}

			st.answer = text
		}

		return st.answer != ""
	case "response.output_item.added":
		i, _ := ev["item"].(object)
		content, _ := i["content"].([]any)

		return i["type"] == "reasoning" || (i["type"] == "message" && i["role"] == "assistant" && len(content) == 0)
	case "response.output_item.done":
		text, ok := screenText([]any{ev["item"]})
		if !ok || (text != "" && st.answer != "") {
			return false
		}

		if text != "" {
			st.answer = text
		}

		return true
	case "response.content_part.added", "response.content_part.done":
		part, _ := ev["part"].(object)

		return part["type"] == "output_text"
	case "response.output_text.delta", "response.output_text.done", "response.output_text.annotation.added",
		"response.reasoning_summary_part.added", "response.reasoning_summary_part.done",
		"response.reasoning_summary_text.delta", "response.reasoning_summary_text.done",
		"response.reasoning_text.delta", "response.reasoning_text.done":
		return true
	}

	return false
}

func screenText(items []any) (string, bool) {
	var answer string

	for _, item := range items {
		i, _ := item.(object)
		if i["status"] != nil && i["status"] != "completed" {
			return "", false
		}

		if i["type"] == "reasoning" {
			continue
		}

		content, _ := i["content"].([]any)
		if answer != "" || i["type"] != "message" || i["role"] != "assistant" ||
			(i["phase"] != nil && i["phase"] != "final_answer") || len(content) != 1 {
			return "", false
		}

		part, _ := content[0].(object)

		answer, _ = part["text"].(string)
		if part["type"] != "output_text" || answer == "" || len(answer) > screenAnswerLimit {
			return "", false
		}
	}

	return answer, true
}

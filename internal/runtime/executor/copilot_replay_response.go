package executor

import (
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type copilotStreamReplay struct {
	remaining   int
	response    []byte
	claude      *kimiThinkingReplayStreamAccumulator
	chat        map[int]*clineResponseChoice
	storedUntil time.Time
	storedItems []copilotStoredItem
}

func newCopilotStreamReplay(p copilotPrepared) copilotStreamReplay {
	if p.replayKey == [32]byte{} {
		return copilotStreamReplay{}
	}
	capture := copilotStreamReplay{remaining: copilotReplaySize}
	switch p.upstream {
	case translator.FormatOpenAIResponse:
		if p.storesNativeResponse() {
			capture.storedUntil = p.started.Add(copilotReplayTTL)
		}
	case translator.FormatClaude:
		capture.claude = newKimiThinkingReplayStreamAccumulator()
	case translator.FormatOpenAI:
		capture.chat = make(map[int]*clineResponseChoice)
	}
	return capture
}

func (c *copilotStreamReplay) observe(p copilotPrepared, payload []byte, root gjson.Result) {
	if c.remaining <= 0 || len(payload) > c.remaining {
		*c = copilotStreamReplay{}
		return
	}
	c.remaining -= len(payload)
	switch p.upstream {
	case translator.FormatOpenAIResponse:
		switch root.Get("type").Str {
		case "response.completed", "response.incomplete":
			c.response = []byte(root.Get("response").Raw)
		case "response.output_item.done":
			if !c.storedUntil.IsZero() {
				item := copilotStoredItem{root.Get("item.id").Str, c.storedUntil}
				c.storedItems = appendCopilotStoredItem(c.storedItems, item)
			}
		}
	case translator.FormatClaude:
		c.claude.observe(encodeSSEDataFrame(payload))
	case translator.FormatOpenAI:
		if err := mergeClineResponseChunk(make(map[string]any), c.chat, payload); err != nil {
			*c = copilotStreamReplay{}
		}
	}
}

func (c *copilotStreamReplay) turn(p copilotPrepared) copilotReplayTurn {
	body := c.response
	if c.claude != nil {
		if content, complete := c.claude.content(); complete {
			body = append([]byte(`{"content":`), content...)
			body = append(body, '}')
		}
	}
	if choice := c.chat[0]; len(c.chat) == 1 && choice != nil {
		indices := make([]int, 0, len(choice.tools))
		for index := range choice.tools {
			indices = append(indices, index)
		}
		slices.Sort(indices)
		for _, index := range indices {
			calls, _ := choice.Message["tool_calls"].([]any)
			choice.Message["tool_calls"] = append(calls, choice.tools[index])
		}
		if encoded, err := json.Marshal([]*clineResponseChoice{choice}); err == nil {
			body = append([]byte(`{"choices":`), encoded...)
			body = append(body, '}')
		}
	}
	turn := buildCopilotReplayTurn(p, body)
	if len(turn.storedItems) == 0 {
		turn.storedItems = c.storedItems
	} else {
		for _, ref := range c.storedItems {
			turn.storedItems = appendCopilotStoredItem(turn.storedItems, ref)
		}
	}
	return turn
}

func copilotVisibleResponse(body []byte, format translator.Format) ([]byte, error) {
	var err error
	remove := func(path string) {
		if err == nil && gjson.GetBytes(body, path).Exists() {
			body, err = sjson.DeleteBytes(body, path)
		}
	}
	switch format {
	case translator.FormatOpenAIResponse:
		for _, path := range []string{"output", "response.output"} {
			for i, item := range gjson.GetBytes(body, path).Array() {
				if item.Get("type").String() == "reasoning" {
					remove(path + "." + strconv.Itoa(i) + ".encrypted_content")
				}
			}
		}
		if gjson.GetBytes(body, "item.type").String() == "reasoning" {
			remove("item.encrypted_content")
		}
	case translator.FormatOpenAI:
		for i := range gjson.GetBytes(body, "choices").Array() {
			for _, projection := range []string{".message", ".delta"} {
				prefix := "choices." + strconv.Itoa(i) + projection
				remove(prefix + ".reasoning_details")
				for _, path := range []string{".reasoning", ".reasoning_content"} {
					if gjson.GetBytes(body, prefix+path).Type != gjson.String {
						remove(prefix + path)
					}
				}
			}
		}
	}
	return body, err
}

package common

import (
	"slices"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// AttachMessageCacheControl 将消息级缓存标记写到最后一个可承载的内容块
func AttachMessageCacheControl(msg []byte, src gjson.Result) []byte {
	content := gjson.GetBytes(msg, "content")
	if content.Type == gjson.String {
		if strings.TrimSpace(content.String()) == "" {
			return msg
		}
		block, _ := sjson.SetRawBytes([]byte(`{"type":"text"}`), "text", []byte(content.Raw))
		block = AttachCacheControl(block, src)
		if !gjson.GetBytes(block, "cache_control").Exists() {
			return msg
		}
		out, err := sjson.SetRawBytes(msg, "content", JoinRawArray([][]byte{block}))
		if err == nil {
			return out
		}
		return msg
	}
	for i, block := range slices.Backward(content.Array()) {
		if !claudeCacheControlBlock(block) {
			continue
		}
		updated := AttachCacheControl([]byte(block.Raw), src)
		if string(updated) != block.Raw {
			out, err := sjson.SetRawBytes(msg, "content."+strconv.Itoa(i), updated)
			if err == nil {
				return out
			}
		}
		break
	}
	return msg
}

func claudeCacheControlBlock(block gjson.Result) bool {
	if !block.IsObject() {
		return false
	}
	switch block.Get("type").String() {
	case "thinking", "redacted_thinking":
		return false
	case "text":
		text := block.Get("text")
		return text.Type == gjson.String && strings.TrimSpace(text.String()) != ""
	default:
		return true
	}
}

// AttachToolMessageCacheControl 将首个有效内容标记或消息标记写到 tool_result 块
func AttachToolMessageCacheControl(msg []byte, src gjson.Result) []byte {
	for index, block := range gjson.GetBytes(msg, "content").Array() {
		if block.Get("type").String() != "tool_result" {
			continue
		}
		updated := []byte(block.Raw)
		content := src.Get("content")
		if content.IsArray() {
			content.ForEach(
				func(_, part gjson.Result) bool {
					updated = AttachCacheControl(updated, part)
					return !gjson.GetBytes(updated, "cache_control").Exists()
				},
			)
		} else if content.IsObject() {
			updated = AttachCacheControl(updated, content)
		}
		if !gjson.GetBytes(updated, "cache_control").Exists() {
			updated = AttachCacheControl(updated, src)
		}
		out, err := sjson.SetRawBytes(msg, "content."+strconv.Itoa(index), updated)
		if err != nil {
			return msg
		}
		return out
	}
	return msg
}

// AttachCacheControl copies a Claude-compatible cache_control object from src onto dst.
func AttachCacheControl(dst []byte, src gjson.Result) []byte {
	block := gjson.ParseBytes(dst)
	if !claudeCacheControlBlock(block) || block.Get("cache_control").Exists() {
		return dst
	}
	cacheControl := src.Get("cache_control")
	if !cacheControl.IsObject() || cacheControl.Get("type").Type != gjson.String ||
		cacheControl.Get("type").String() != "ephemeral" {
		return dst
	}
	out, err := sjson.SetRawBytes(dst, "cache_control", []byte(cacheControl.Raw))
	if err != nil {
		return dst
	}
	return out
}

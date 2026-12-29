package session

import (
	"bytes"
	"net/http"
	"regexp"
	"strings"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	sdktranslator "github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

const ClaudeGPTCompactionPrefix = "cpa-gpt-compact-v1:"

var claudeGPTCompactionPlaceholder = regexp.MustCompile(`^<[A-Za-z][A-Za-z0-9_-]{0,63}>$`)

func ClaudeGPTCompactionError() error {
	return ClaudeThreadRequestError(
		http.StatusBadRequest,
		"GPT native history requires the original Claude Code session, model, account and CPA API key. "+
			"Run /compact there before switching. If the record is unavailable, restore the original history.",
	)
}

// ClaudeGPTCompactionMarker 只识别用户消息中的独立摘要行，保留行内引用、工具结果和普通密文
func ClaudeGPTCompactionMarker(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (string, error) {
	if opts.SourceFormat != sdktranslator.FormatClaude {
		return "", nil
	}
	marker, err := claudeGPTMarker(req.Payload)
	if err != nil {
		return "", err
	}
	if len(opts.OriginalRequest) > 0 && !bytes.Equal(req.Payload, opts.OriginalRequest) {
		original, err := claudeGPTMarker(opts.OriginalRequest)
		if err != nil || original != marker {
			return "", ClaudeGPTCompactionError()
		}
	}
	return marker, nil
}

func claudeGPTMarker(body []byte) (string, error) {
	if !bytes.Contains(body, []byte(ClaudeGPTCompactionPrefix)) && !bytes.Contains(body, []byte(`\u`)) {
		return "", nil
	}
	var marker string
	var invalid bool
	inspect := func(text string) {
		if !strings.Contains(text, ClaudeGPTCompactionPrefix) {
			return
		}
		for line := range strings.SplitSeq(text, "\n") {
			line = strings.TrimSpace(line)
			record, ok := strings.CutPrefix(line, ClaudeGPTCompactionPrefix)
			if !ok || claudeGPTCompactionPlaceholder.MatchString(record) {
				continue
			}
			if marker != "" || len(line) > 1<<20 || record == "" {
				invalid = true
				return
			}
			marker = line
		}
	}
	util.ParseGJSONBytesNoCopy(body).Get("messages").ForEach(
		func(_, message gjson.Result) bool {
			if message.Get("role").Str != "user" {
				return true
			}
			content := message.Get("content")
			if content.Type == gjson.String {
				inspect(content.Str)
			} else if content.IsArray() {
				content.ForEach(
					func(_, part gjson.Result) bool {
						if part.Get("type").Str == "text" {
							inspect(part.Get("text").Str)
						}
						return !invalid
					},
				)
			}
			return !invalid
		},
	)
	if invalid {
		return "", ClaudeGPTCompactionError()
	}
	return marker, nil
}

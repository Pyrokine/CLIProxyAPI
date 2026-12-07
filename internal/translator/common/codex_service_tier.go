package common

import (
	"strings"

	"github.com/tidwall/gjson"
)

// CodexServiceTier selects the first supported string tier across input aliases.
func CodexServiceTier(values ...gjson.Result) string {
	for _, value := range values {
		if value.Type != gjson.String {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(value.Str)) {
		case "priority", "fast":
			return "priority"
		case "ultrafast":
			return "ultrafast"
		}
	}
	return ""
}

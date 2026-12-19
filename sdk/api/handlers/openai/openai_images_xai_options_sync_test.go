package openai

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestXAIImagesOptionsReachRequests(t *testing.T) {
	for _, tt := range []struct {
		name           string
		body           []byte
		edit           bool
		wantRatio      string
		wantQuality    string
		wantResolution string
	}{
		{
			"generation aspect ratio",
			[]byte(`{"model":"grok-imagine-image","prompt":"draw","aspect_ratio":"9:20","quality":" high "}`), false,
			"9:20", "high", "1k",
		},
		{
			"generation size", []byte(`{"model":"grok-imagine-image","prompt":"draw","size":"20:9","quality":"low"}`),
			false, "20:9", "low", "1k",
		},
		{
			"edit", []byte(`{"model":"grok-imagine-image","prompt":"edit","size":"9:20","quality":"medium"}`), true,
			"9:20", "medium", "",
		},
		{"1080p landscape", []byte(`{"size":"1920x1080"}`), false, "16:9", "", "2k"},
		{"1080p portrait edit", []byte(`{"size":" 1080X1920 "}`), true, "9:16", "", "2k"},
		{"explicit resolution", []byte(`{"size":"1920x1080","resolution":"1K"}`), false, "16:9", "", "1k"},
		{"2K square", []byte(`{"size":"2048x2048"}`), false, "1:1", "", "2k"},
	} {
		t.Run(
			tt.name, func(t *testing.T) {
				var request []byte
				if tt.edit {
					aspectRatio, resolution, quality, count := xaiImagesEditOptionsFromJSON(tt.body)
					request = buildXAIImagesEditRequest(
						"grok-imagine-image", "edit", []string{"https://example.invalid/image.png"}, "url", aspectRatio,
						resolution, quality, count,
					)
				} else {
					request = buildXAIImagesGenerationsRequest(tt.body, "grok-imagine-image", "url")
				}
				if got := gjson.GetBytes(request, "aspect_ratio").String(); got != tt.wantRatio {
					t.Errorf("aspect_ratio = %q, want %q; payload=%s", got, tt.wantRatio, request)
				}
				if got := gjson.GetBytes(request, "resolution").String(); got != tt.wantResolution {
					t.Errorf("resolution = %q, want %q; payload=%s", got, tt.wantResolution, request)
				}
				if got := gjson.GetBytes(request, "quality").String(); got != tt.wantQuality {
					t.Errorf("quality = %q, want %q; payload=%s", got, tt.wantQuality, request)
				}
			},
		)
	}
}

package openai

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestVideosCreateRejectsMalformedForms(t *testing.T) {
	for _, tc := range []struct{ name, contentType, body string }{
		{"urlencoded", "application/x-www-form-urlencoded", "prompt=fixture&bad=%ZZ"},
		{
			"multipart", "multipart/form-data; boundary=fixture",
			"--fixture\r\nContent-Disposition: form-data; name=\"prompt\"\r\n\r\nfixture",
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(tc.body))
				ctx.Request.Header.Set("Content-Type", tc.contentType)
				(&APIHandler{}).VideosCreate(ctx)
				result := gjson.ParseBytes(recorder.Body.Bytes())
				code := result.Get("error.code").String()
				if recorder.Code != http.StatusBadRequest || code != "invalid_request_error" ||
					!strings.Contains(result.Get("error.message").String(), "parse video form:") {
					t.Fatalf("malformed form status = %d, response = %s", recorder.Code, recorder.Body.String())
				}
			},
		)
	}
}

func TestVideoFormPreservesReferenceURLs(t *testing.T) {
	values := url.Values{
		"reference_image_urls": {
			"data:image/png;base64,YQ==,https://images.example/legacy.png",
			`["https://images.example/example,a.png",{"image_url":{"url":"https://images.example/nested.png"}}]`,
		},
		"reference_image_urls[]": {"https://images.example/bracket.png", `["https://images.example/array.png"]`},
	}
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	for key, fields := range values {
		for _, field := range fields {
			if err := writer.WriteField(key, field); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"data:image/png;base64,YQ==",
		"https://images.example/legacy.png",
		"https://images.example/example,a.png",
		"https://images.example/nested.png",
		"https://images.example/bracket.png",
		"https://images.example/array.png",
	}
	for _, tc := range []struct{ name, contentType, body string }{
		{"urlencoded", "application/x-www-form-urlencoded", values.Encode()},
		{"multipart", writer.FormDataContentType(), form.String()},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(tc.body))
				ctx.Request.Header.Set("Content-Type", tc.contentType)
				body, err := readVideosCreateRequest(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var actual []string
				for _, item := range gjson.GetBytes(body, "reference_image_urls").Array() {
					actual = append(actual, item.String())
				}
				if !slices.Equal(actual, want) {
					t.Fatalf("reference URLs = %#v, want %#v", actual, want)
				}
			},
		)
	}
}

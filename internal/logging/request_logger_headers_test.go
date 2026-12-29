package logging

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRequestLogOrdersHeaderNamesOnly(t *testing.T) {
	headers := http.Header{
		"X-Trace": {"last", "first"},
		"Cookie":  {"cookie-secret-value"},
		"Accept":  {"application/json"},
	}
	const want = "Accept: application/json\nCookie: cook...alue\nX-Trace: last\nX-Trace: first\n"
	var out bytes.Buffer
	if err := writeRequestInfoWithBody(&out, "/v1/responses", http.MethodPost, headers, nil, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := writeResponseSection(&out, http.StatusOK, true, headers, nil, nil, true, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), want) != 2 || strings.Contains(out.String(), "cookie-secret-value") {
		t.Fatalf("unexpected request or response headers: %s", &out)
	}
}

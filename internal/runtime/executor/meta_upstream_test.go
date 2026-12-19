package executor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/executor/helps"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestMetaTransportBoundaries(t *testing.T) {
	cfg := &config.Config{}
	cfg.Meta.ConnectionPool.Enabled = new(true)
	e := NewMetaExecutor(cfg)
	a := &cliproxyauth.Auth{ID: t.Name(), Provider: "meta", Attributes: map[string]string{"api_key": "fixture"}}
	t.Cleanup(func() { CloseMetaAuthIdleTransports(a) })
	for _, custom := range []*http.Transport{
		{DialTLSContext: func(context.Context, string, string) (net.Conn, error) { return nil, net.ErrClosed }},
		{DialTLS: func(string, string) (net.Conn, error) { return nil, net.ErrClosed }},
	} {
		ctx := util.WithRoundTripper(t.Context(), custom)
		if e.httpClient(ctx, a, "responses").Transport != custom {
			t.Fatal("custom TLS transport replaced")
		}
	}
	base := &http.Transport{ForceAttemptHTTP2: true}
	ctx := util.WithRoundTripper(t.Context(), base)
	tr := e.httpClient(ctx, a, "responses").Transport.(*helps.CachedTransport)
	if !tr.Protocols.HTTP1() || tr.Protocols.HTTP2() || tr.ForceAttemptHTTP2 || tr.DisableKeepAlives ||
		tr.IdleConnTimeout != time.Minute || tr.MaxIdleConnsPerHost != 2 ||
		!base.ForceAttemptHTTP2 || base.Protocols != nil {
		t.Fatal("unexpected transport settings or mutated caller transport")
	}
	if e.httpClient(ctx, a, "responses").Transport != tr || e.httpClient(ctx, a, "relay").Transport == tr {
		t.Fatal("lane isolation")
	}
	a.Attributes["api_key"] = "rotated"
	if e.httpClient(ctx, a, "responses").Transport == tr {
		t.Fatal("shared pool after rotation")
	}
	a.Attributes["api_key"] = "fixture"
	CloseMetaAuthIdleTransports(a)
	if e.httpClient(ctx, a, "responses").Transport == tr {
		t.Fatal("retired pool retained")
	}
	cfg.Meta.ConnectionPool.IdleConnTimeout = "30m"
	cfg.Meta.ConnectionPool.MaxIdleConnsPerHost = new(120)
	a.ProxyURL = "http://proxy.invalid:8080"
	proxied := e.httpClient(ctx, a, "responses").Transport.(*helps.CachedTransport)
	if proxied.Proxy == nil || proxied.IdleConnTimeout != 10*time.Minute || proxied.MaxIdleConnsPerHost != 100 {
		t.Fatal("proxy choice or pool caps not applied")
	}
	cfg.Meta.ConnectionPool.Enabled = new(false)
	if !e.httpClient(ctx, a, "responses").Transport.(*helps.CachedTransport).DisableKeepAlives {
		t.Fatal("explicit false")
	}
	a.ProxyURL = "not-a-proxy"
	if _, ok := e.httpClient(ctx, a, "responses").Transport.(proxyErrorTransport); !ok {
		t.Fatal("invalid proxy accepted")
	}
}

func TestMetaToolSchemaReferences(t *testing.T) {
	const complexSchema = `{"$defs":{"nested":{"$id":"other","type":"object"}},"$ref":"#/$defs/nested"}`
	payload := []byte(`{"input":"hello","tools":[{"type":"namespace","name":"ns","tools":[
		{"type":"function","name":"f","parameters":{"$defs":{"text":{"type":"string"}},
		"properties":{"key":{"$ref":"#/$defs/text"}}}}]},
		{"type":"function","name":"g","parameters":` + complexSchema + `},
		{"type":"function","name":"h","parameters":{"properties":{"tree":{"type":"array",
		"items":{"$ref":"#/properties/tree"}}}}}]}`)
	p, err := NewMetaExecutor(&config.Config{}).prepareResponsesRequest(
		t.Context(),
		cliproxyexecutor.Request{Model: "muse-ember-1.1", Payload: payload},
		cliproxyexecutor.Options{SourceFormat: translator.FormatCodex}, true,
	)
	if err != nil {
		t.Fatal(err)
	}
	tools := gjson.GetBytes(p.body, "tools")
	if tools.Get("0.tools.0.parameters.properties.key.type").Str != "string" ||
		tools.Get("0.tools.0.parameters.$defs").Exists() ||
		tools.Get("1.parameters").Raw != complexSchema ||
		tools.Get("2.parameters.properties.tree.items.type").Str != "array" ||
		tools.Get("2.parameters.properties.tree.items.items.$ref").Exists() {
		t.Fatal(tools.Raw)
	}
}

func TestMetaUnresolvedAndLargeToolSchemas(t *testing.T) {
	const unresolved = `{"$defs":{"b":true},"properties":{"a":{"type":"string"},
		"copy":{"$ref":"#/properties/a"},"flag":{"$ref":"#/$defs/b"}}}`
	large := `{"$defs":{"a":{"description":"` + strings.Repeat("x", 256<<10) + `"}},"$ref":"#/$defs/a"}`
	var defs []byte
	for i := range 64 {
		defs = fmt.Appendf(defs, `"%d":{"$ref":"#/$defs/%d"},`, i, i+1)
	}
	deep := `{"$defs":{` + string(defs) + `"64":{"type":"string"}},"$ref":"#/$defs/0"}`
	body := []byte(`{"tools":[{"type":"function","parameters":` + unresolved + `},` +
		`{"type":"function","parameters":` + large + `},{"type":"function","parameters":` + deep + `}]}`)
	out, err := inlineMetaToolSchemas(body, gjson.GetBytes(body, "tools"), "tools")
	if err != nil || !gjson.GetBytes(out, "tools.0.parameters.$defs.b").Bool() ||
		gjson.GetBytes(out, "tools.0.parameters.properties.copy.type").Str != "string" ||
		gjson.GetBytes(out, "tools.0.parameters.properties.flag.$ref").Str != "#/$defs/b" ||
		gjson.GetBytes(out, "tools.1.parameters").Raw != large ||
		gjson.GetBytes(out, "tools.2.parameters").Raw != deep {
		t.Fatalf("unresolved or oversized schema lost its source: %v", err)
	}
	kimi, err := normalizeKimiTools(body)
	if err != nil || !gjson.GetBytes(kimi, "tools.0.parameters.$defs.b").Bool() ||
		gjson.GetBytes(kimi, "tools.1.parameters").Raw != large ||
		gjson.GetBytes(kimi, "tools.2.parameters").Raw != deep {
		t.Fatalf("Kimi removed definitions still in use: %v", err)
	}
}

func TestMetaUsageWaitsForDelivery(t *testing.T) {
	writeErr := errors.New("write failed")
	for _, tc := range []struct {
		legacy bool
		err    error
	}{{false, nil}, {false, writeErr}, {true, nil}, {true, writeErr}} {
		manager := usage.NewManager(2)
		capture := &xaiOutcomeUsage{records: make(chan usage.Record, 2)}
		manager.Register(capture)
		manager.Start(t.Context())
		t.Cleanup(manager.Stop)
		ctx, cancel := context.WithCancel(usage.WithManager(t.Context(), manager))
		var ack func(error)
		if tc.legacy {
			ctx, ack = usage.WithStreamDelivery(ctx)
			t.Cleanup(func() { ack(context.Canceled) })
		} else {
			ctx = cliproxyexecutor.WithStreamDeliveryAcknowledgement(ctx)
		}
		ctx = util.WithRoundTripper(
			ctx, copilotTestTransport(
				func(r *http.Request) (*http.Response, error) {
					return copilotTestResponse(
						r, `data: {"type":"response.completed","response":{"id":"response-test",`+
							`"status":"completed","output":[],"usage":`+
							`{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`+"\n\n",
					), nil
				},
			),
		)
		a := &cliproxyauth.Auth{ID: t.Name(), Provider: "meta", Attributes: map[string]string{"api_key": "fixture"}}
		stream, err := NewMetaExecutor(&config.Config{}).ExecuteStream(
			ctx, a,
			cliproxyexecutor.Request{Model: "test", Payload: []byte(`{"input":"hi"}`)},
			cliproxyexecutor.Options{SourceFormat: translator.FormatCodex},
		)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		for chunk := range stream.Chunks {
			if chunk.Err != nil {
				cancel()
				t.Fatal(chunk.Err)
			}
			if chunk.Terminal && !tc.legacy {
				ack = chunk.Acknowledge
			}
		}
		cancel()
		if ack == nil || tc.legacy != usage.StreamDeliverySupported(ctx) {
			t.Fatal("missing delivery acknowledgement")
		}
		if len(capture.records) != 0 {
			t.Fatal("usage published before acknowledgement")
		}
		ack(tc.err)
		select {
		case record := <-capture.records:
			manager.Stop()
			if len(capture.records) != 0 || record.Failed != (tc.err != nil) || record.Detail.TotalTokens != 5 {
				t.Fatalf("legacy=%t usage=%+v", tc.legacy, record)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("legacy=%t missing usage after acknowledgement", tc.legacy)
		}
	}
}

package gemini

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	sdkconfig "github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/api/handlers"
	coreexecutor "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/executor"
	"github.com/gin-gonic/gin"
)

type geminiDeliveryWriter struct {
	gin.ResponseWriter
	events *[]string
}

func (w *geminiDeliveryWriter) Write(payload []byte) (int, error) {
	*w.events = append(*w.events, "write")
	return w.ResponseWriter.Write(payload)
}

func (w *geminiDeliveryWriter) FlushError() error {
	*w.events = append(*w.events, "flush")
	return nil
}

func newGeminiDeliveryContext(events *[]string) *gin.Context {
	gin.SetMode(gin.TestMode)
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Writer = &geminiDeliveryWriter{ResponseWriter: context.Writer, events: events}
	context.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini:streamGenerateContent", nil)
	return context
}

func geminiDeliveryChunks(t *testing.T, events *[]string, payload, event string) <-chan coreexecutor.StreamChunk {
	t.Helper()
	ack := func(name string) func(error) {
		return func(err error) {
			if err != nil {
				t.Errorf("%s acknowledgement error = %v", name, err)
			}
			*events = append(*events, name+"_ack")
		}
	}
	data := make(chan coreexecutor.StreamChunk, 2)
	data <- coreexecutor.StreamChunk{Payload: []byte(payload), Acknowledge: ack(event)}
	data <- coreexecutor.StreamChunk{Terminal: true, Acknowledge: ack("terminal")}
	close(data)
	return data
}

func TestForwardGeminiStreamAcknowledgesFinalWrites(t *testing.T) {
	events := make([]string, 0, 7)
	context := newGeminiDeliveryContext(&events)
	data := geminiDeliveryChunks(t, &events, `{"candidates":[]}`, "payload")
	var canceledWith error
	handler := NewAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))

	handler.forwardGeminiStream(
		context, context.Writer, "", func(err error) { canceledWith = err }, data, nil,
	)

	if canceledWith != nil {
		t.Fatalf("cancel error = %v, want nil", canceledWith)
	}
	want := []string{"write", "write", "write", "flush", "payload_ack", "flush", "terminal_ack"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
}

func TestForwardGeminiCLIStreamAcknowledgesSuppressedDoneChunk(t *testing.T) {
	events := make([]string, 0, 4)
	context := newGeminiDeliveryContext(&events)
	data := geminiDeliveryChunks(t, &events, "[DONE]", "done")
	var canceledWith error
	handler := NewCLIAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))

	handler.forwardCLIStream(
		context, context.Writer, "", func(err error) { canceledWith = err }, data, nil,
	)

	if canceledWith != nil {
		t.Fatalf("cancel error = %v, want nil", canceledWith)
	}
	want := []string{"flush", "done_ack", "flush", "terminal_ack"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
}

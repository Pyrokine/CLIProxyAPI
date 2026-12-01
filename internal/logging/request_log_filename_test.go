package logging

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRequestLogFilenameValidation(t *testing.T) {
	for _, name := range []string{"", ".", "report..log", "section/part.log", `section\part.log`, "part\n.log"} {
		if validRequestLogFilename(name) {
			t.Errorf("accepted non-basename %q", name)
		}
	}
	logger := NewFileRequestLogger(true, t.TempDir(), "", 0)
	name := logger.generateFilename("/v1/models?view=full", "client-request")
	if !strings.HasPrefix(name, "v1-models-") || !strings.HasSuffix(name, "-client-request.log") ||
		requestIDFromRequestLogFileName(name) != "client-request" {
		t.Fatalf("valid request filename = %q", name)
	}
	name = logger.generateFilename(`/v1/group\models`, "client-request")
	if !strings.HasPrefix(name, "v1-group-models-") {
		t.Fatalf("cross-platform path did not produce a portable basename: %q", name)
	}
	if err := writeRequestLogAtomically(
		logger, filepath.Join(logger.logsDir, "report..log"), func(io.Writer) error {
			t.Fatal("invalid basename reached the publisher")
			return nil
		},
	); err == nil {
		t.Fatal("publisher accepted an invalid basename")
	}
	if err := writeRequestLogAtomically(
		logger, filepath.Join(t.TempDir(), "normal.log"), func(io.Writer) error {
			t.Fatal("publisher reached an unrelated directory")
			return nil
		},
	); err == nil {
		t.Fatal("publisher accepted a destination outside its log directory")
	}
	assertNoRequestLogPublishArtifacts(t, logger.logsDir)
}

func TestPublishedRequestLogsPreserveLogicalID(t *testing.T) {
	logger := NewFileRequestLogger(true, t.TempDir(), "", 1)
	sink := &recordingRequestLogArtifactSink{}
	logger.SetRequestLogArtifactSink(sink)
	const syntheticID = "client/segment"
	if err := logRequestForArtifactTest(logger, syntheticID); err != nil {
		t.Fatal(err)
	}
	writer, err := logger.LogStreamingRequest("/v1/responses", http.MethodPost, nil, nil, syntheticID)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteStatus(clientClosedRequestStatus, nil); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	artifacts := sink.artifactsFor(syntheticID)
	if len(artifacts) != 2 || !strings.HasPrefix(artifacts[0].FileName, "error-") ||
		strings.HasPrefix(artifacts[1].FileName, "error-") {
		t.Fatalf("failed and canceled requests were not preserved separately: %#v", artifacts)
	}
	for _, artifact := range artifacts {
		if !validRequestLogFilename(artifact.FileName) || requestIDFromRequestLogFileName(artifact.FileName) != "" {
			t.Fatalf("file suffix incorrectly exposed or replaced the logical request ID: %#v", artifact)
		}
		if _, err := os.Stat(filepath.Join(logger.logsDir, artifact.FileName)); err != nil {
			t.Fatal(err)
		}
	}
}

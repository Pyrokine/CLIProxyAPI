package httpwire

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/textproto"
	"testing"
)

func TestCopyMultipartFilesPreservesInputHeadersAndData(t *testing.T) {
	var input bytes.Buffer
	source := multipart.NewWriter(&input)
	part, err := source.CreatePart(
		textproto.MIMEHeader{
			"Content-Disposition": {multipart.FileContentDisposition("input", "image.bin")},
			"X-Description":       {"sample"},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "image contents"); err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&input, source.Boundary()).ReadForm(1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(
		func() {
			if err := form.RemoveAll(); err != nil {
				t.Error(err)
			}
		},
	)
	if len(form.File["input"]) != 1 {
		t.Fatal("expected one input file")
	}
	file := form.File["input"][0]
	var output bytes.Buffer
	target := multipart.NewWriter(&output)
	if err := CopyMultipartFiles(
		target, map[string][]*multipart.FileHeader{"image": {nil, file}}, func(err error) {
			t.Error(err)
		},
	); err != nil {
		t.Fatal(err)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	if file.Header.Get("Content-Type") != "" || file.Header.Get("Content-Disposition") !=
		multipart.FileContentDisposition("input", "image.bin") {
		t.Fatalf("input headers changed: %v", file.Header)
	}
	copiedPart, err := multipart.NewReader(&output, target.Boundary()).NextPart()
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(copiedPart)
	if err != nil || string(data) != "image contents" {
		t.Fatalf("file contents = %q, error = %v", data, err)
	}
	if copiedPart.FormName() != "image" || copiedPart.FileName() != "image.bin" ||
		copiedPart.Header.Get("Content-Type") != "application/octet-stream" ||
		copiedPart.Header.Get("X-Description") != "sample" {
		t.Fatalf("copied headers = %v", copiedPart.Header)
	}
}

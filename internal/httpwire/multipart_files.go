package httpwire

import (
	"fmt"
	"io"
	"mime/multipart"
	"net/textproto"
	"slices"
)

// CopyMultipartFiles writes parsed file parts and reports close failures even when a copy also fails.
func CopyMultipartFiles(
	writer *multipart.Writer,
	files map[string][]*multipart.FileHeader,
	reportCloseError func(error),
) error {
	for field, headers := range files {
		for _, file := range headers {
			if file == nil {
				continue
			}
			header := make(textproto.MIMEHeader, len(file.Header)+2)
			for name, values := range file.Header {
				header[name] = slices.Clone(values)
			}
			header.Set("Content-Disposition", multipart.FileContentDisposition(field, file.Filename))
			if header.Get("Content-Type") == "" {
				header.Set("Content-Type", "application/octet-stream")
			}
			part, errCreate := writer.CreatePart(header)
			if errCreate != nil {
				return fmt.Errorf("create file field %s failed: %w", field, errCreate)
			}
			src, errOpen := file.Open()
			if errOpen != nil {
				return fmt.Errorf("open upload file failed: %w", errOpen)
			}
			_, errCopy := io.Copy(part, src)
			if errClose := src.Close(); errClose != nil {
				reportCloseError(errClose)
				if errCopy == nil {
					errCopy = errClose
				}
			}
			if errCopy != nil {
				return fmt.Errorf("copy upload file failed: %w", errCopy)
			}
		}
	}
	return nil
}

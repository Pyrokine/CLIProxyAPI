package cmd

import (
	"io"
	"testing"
	"testing/synctest"
)

func TestProjectChoiceUsesPendingTerminalRead(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			reader, writer := io.Pipe()
			defer func() {
				_ = writer.Close()
				_ = reader.Close()
			}()
			prompt := projectPrompt(reader, io.Discard)
			callback, project := make(chan string, 1), make(chan string, 1)
			go func() {
				line, _ := prompt("Paste the callback URL: ")
				callback <- line
			}()
			synctest.Wait()
			go func() {
				line, _ := prompt("Select a project: ")
				project <- line
			}()
			synctest.Wait()
			if _, err := io.WriteString(writer, "2\n3\n"); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			select {
			case line := <-project:
				if line != "2" {
					t.Fatalf("project choice = %q; want 2", line)
				}
			default:
				t.Fatal("the previous prompt consumed the project choice")
			}
			if line := <-callback; line != "2" {
				t.Fatalf("pending terminal read = %q; want 2", line)
			}
			if line, err := prompt("Next project: "); err != nil || line != "3" {
				t.Fatalf("next prompt returned %q, %v; want 3", line, err)
			}
		},
	)
}

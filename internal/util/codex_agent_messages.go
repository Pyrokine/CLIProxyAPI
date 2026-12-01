package util

import "github.com/tidwall/sjson"

// NormalizeCodexAgentTextPart replaces a Codex agent's encrypted content field with input text.
func NormalizeCodexAgentTextPart(payload []byte, path, text string) ([]byte, error) {
	updated, err := sjson.SetBytes(payload, path+".type", "input_text")
	if err != nil {
		return nil, err
	}
	updated, err = sjson.SetBytes(updated, path+".text", text)
	if err != nil {
		return nil, err
	}
	return sjson.DeleteBytes(updated, path+".encrypted_content")
}

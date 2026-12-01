package config

import (
	"bytes"
	"errors"
	"io"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const configUTF8BOM = "\xef\xbb\xbf"

// YAMLWritableEncoding reports whether the YAML can be re-encoded without changing its character encoding.
func YAMLWritableEncoding(data []byte) bool {
	return utf8.Valid(data) && bytes.IndexByte(data, 0) < 0
}

// PreserveConfigYAMLBOM retains the UTF-8 byte order mark when a document is re-encoded.
func PreserveConfigYAMLBOM(original, encoded []byte) []byte {
	if bytes.HasPrefix(original, []byte(configUTF8BOM)) {
		return append([]byte(configUTF8BOM), encoded...)
	}
	return encoded
}

func decodeConfigYAMLStream(data []byte, forWrite bool) (yaml.Node, error) {
	var first yaml.Node
	if forWrite && !YAMLWritableEncoding(data) {
		return first, errors.New("config YAML writes require UTF-8 without NUL bytes")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&first); err != nil {
		if err == io.EOF {
			return first, nil
		}
		return first, err
	}
	for {
		var next yaml.Node
		if err := decoder.Decode(&next); err == io.EOF {
			return first, nil
		} else if err != nil {
			return first, err
		} else if forWrite {
			return first, errors.New("config YAML writes require a single document")
		}
	}
}

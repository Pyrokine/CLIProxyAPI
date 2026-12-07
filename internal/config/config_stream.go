package config

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const configUTF8BOM = "\xef\xbb\xbf"

// ConfigYAMLText decodes supported YAML encodings without changing line endings.
func ConfigYAMLText(data []byte) ([]byte, error) {
	if bytes.HasPrefix(data, []byte{0xff, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xff}) {
		if len(data)%2 != 0 {
			return nil, errors.New("config YAML has an incomplete UTF-16 code unit")
		}
		var order binary.ByteOrder = binary.LittleEndian
		if data[0] == 0xfe {
			order = binary.BigEndian
		}
		var text strings.Builder
		for i := 2; i < len(data); i += 2 {
			unit := order.Uint16(data[i:])
			r := rune(unit)
			if unit >= 0xd800 && unit <= 0xdbff {
				if i+3 >= len(data) {
					return nil, errors.New("config YAML has an incomplete UTF-16 surrogate pair")
				}
				next := order.Uint16(data[i+2:])
				if next < 0xdc00 || next > 0xdfff {
					return nil, errors.New("config YAML has an invalid UTF-16 surrogate pair")
				}
				r = utf16.DecodeRune(rune(unit), rune(next))
				i += 2
			} else if unit >= 0xdc00 && unit <= 0xdfff {
				return nil, errors.New("config YAML has an invalid UTF-16 surrogate pair")
			}
			if r == 0 {
				return nil, errors.New("config YAML contains NUL bytes")
			}
			text.WriteRune(r)
		}
		return []byte(text.String()), nil
	}
	data = bytes.TrimPrefix(data, []byte(configUTF8BOM))
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("config YAML requires UTF-8 or BOM-marked UTF-16 without NUL characters")
	}
	return data, nil
}

// ConfigYAMLParsingBytes normalizes line endings only in the parser's view.
func ConfigYAMLParsingBytes(data []byte) ([]byte, error) {
	text, err := ConfigYAMLText(data)
	if err != nil {
		return nil, err
	}
	text = bytes.ReplaceAll(text, []byte("\r\n"), []byte("\n"))
	return bytes.ReplaceAll(text, []byte("\r"), []byte("\n")), nil
}

func YAMLWritableEncoding(data []byte) bool {
	return utf8.Valid(data) && bytes.IndexByte(data, 0) < 0
}

// PreserveConfigYAMLBOM encodes UTF-8 text with the source file's encoding and BOM.
func PreserveConfigYAMLBOM(original, encoded []byte) []byte {
	encoded = bytes.TrimPrefix(encoded, []byte(configUTF8BOM))
	if bytes.HasPrefix(original, []byte{0xff, 0xfe}) || bytes.HasPrefix(original, []byte{0xfe, 0xff}) {
		var order binary.ByteOrder = binary.LittleEndian
		if original[0] == 0xfe {
			order = binary.BigEndian
		}
		units := utf16.Encode([]rune(string(encoded)))
		data := make([]byte, 2+2*len(units))
		copy(data, original[:2])
		for i, unit := range units {
			order.PutUint16(data[2+2*i:], unit)
		}
		return data
	}
	if bytes.HasPrefix(original, []byte(configUTF8BOM)) {
		return append([]byte(configUTF8BOM), encoded...)
	}
	return encoded
}

// DecodeConfigYAMLDocuments validates the complete stream and returns its document nodes.
func DecodeConfigYAMLDocuments(data []byte) ([]*yaml.Node, error) {
	view, err := ConfigYAMLParsingBytes(data)
	if err != nil {
		return nil, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(view))
	var documents []*yaml.Node
	for {
		document := new(yaml.Node)
		if err := decoder.Decode(document); err == io.EOF {
			return documents, nil
		} else if err != nil {
			return nil, err
		}
		documents = append(documents, document)
	}
}

func decodeConfigYAMLStream(data []byte, _ bool) (yaml.Node, error) {
	documents, err := DecodeConfigYAMLDocuments(data)
	if err != nil || len(documents) == 0 {
		return yaml.Node{}, err
	}
	return *documents[0], nil
}

// RewriteConfigYAML updates the first document while retaining the archived stream suffix.
func RewriteConfigYAML(original []byte, document *yaml.Node) ([]byte, error) {
	return RewriteConfigYAMLDocuments(original, []*yaml.Node{document})
}

type configYAMLEdit struct {
	start, end int
	text       string
}

// ConfigYAMLScalarSource provides original tokens for destination-to-source scalar nodes.
type ConfigYAMLScalarSource struct {
	Data  []byte
	Root  *yaml.Node
	Nodes map[*yaml.Node]*yaml.Node
}

type configYAMLScalarToken struct {
	text   string
	indent int
}

// RewriteConfigYAMLDocuments changes scalar tokens in place and re-encodes structural edits.
func RewriteConfigYAMLDocuments(original []byte, changed []*yaml.Node, restored ...ConfigYAMLScalarSource) (
	[]byte,
	error,
) {
	before, err := DecodeConfigYAMLDocuments(original)
	if err != nil || len(changed) > len(before) {
		return nil, fmt.Errorf("decode config YAML for editing: %w", err)
	}
	raw, err := ConfigYAMLText(original)
	if err != nil {
		return nil, err
	}
	text := string(raw)
	starts := configYAMLLineStarts(text)
	var sourceTokens map[*yaml.Node]configYAMLScalarToken
	if len(restored) > 0 {
		sourceTokens, err = configYAMLSourceTokens(restored[0])
		if err != nil {
			return nil, err
		}
	}
	var edits []configYAMLEdit
	for i, document := range changed {
		var local []configYAMLEdit
		if configYAMLTokenEdits(text, starts, before[i], document, 0, sourceTokens, &local) {
			edits = append(edits, local...)
			continue
		}
		start := 0
		if i > 0 {
			start = configYAMLOffset(text, starts, before[i].Line, 1)
		}
		end := len(text)
		if i+1 < len(before) {
			end = configYAMLOffset(text, starts, before[i+1].Line, 1)
		}
		// An explicit document-end marker belongs to the untouched suffix.
		for line := before[i].Content[0].Line; line <= len(starts); line++ {
			offset := configYAMLOffset(text, starts, line, 1)
			if offset >= end {
				break
			}
			if strings.HasPrefix(text[offset:], "...") && (offset+3 == len(text) || strings.ContainsRune(
				" \t\r\n", rune(text[offset+3]),
			)) {
				end = offset
				break
			}
		}
		var output bytes.Buffer
		encoder := yaml.NewEncoder(&output)
		encoder.SetIndent(2)
		if err := encoder.Encode(document); err != nil {
			_ = encoder.Close()
			return nil, err
		}
		if err := encoder.Close(); err != nil {
			return nil, err
		}
		rendered := output.String()
		if i > 0 {
			rendered = "---\n" + rendered
		}
		edits = append(edits, configYAMLEdit{start, end, rendered})
	}
	slices.SortFunc(edits, func(a, b configYAMLEdit) int { return b.start - a.start })
	previous := len(text) + 1
	for _, edit := range edits {
		if edit.start < 0 || edit.end < edit.start || edit.end > previous {
			return nil, errors.New("config YAML edits overlap")
		}
		text = text[:edit.start] + edit.text + text[edit.end:]
		previous = edit.start
	}
	encoded := PreserveConfigYAMLBOM(original, []byte(text))
	after, err := DecodeConfigYAMLDocuments(encoded)
	if err != nil || len(after) != len(before) {
		return nil, errors.New("config YAML edit produced an invalid document stream")
	}
	for i, document := range changed {
		if !configYAMLNodesEqual(after[i], document) {
			return nil, errors.New("config YAML edit changed an unrelated value")
		}
	}
	return encoded, nil
}

func configYAMLSourceTokens(source ConfigYAMLScalarSource) (map[*yaml.Node]configYAMLScalarToken, error) {
	data, err := ConfigYAMLText(source.Data)
	if err != nil {
		return nil, err
	}
	text := string(data)
	starts := configYAMLLineStarts(text)
	destinations := make(map[*yaml.Node][]*yaml.Node)
	for destination, original := range source.Nodes {
		destinations[original] = append(destinations[original], destination)
	}
	tokens := make(map[*yaml.Node]configYAMLScalarToken, len(source.Nodes))
	var visit func(*yaml.Node, int) error
	visit = func(node *yaml.Node, indent int) error {
		if node == nil {
			return nil
		}
		if targets := destinations[node]; len(targets) > 0 {
			start := configYAMLOffset(text, starts, node.Line, node.Column)
			_, end := configYAMLScalarSpan(text, start, node, indent)
			if node.Kind != yaml.ScalarNode || end < start {
				return errors.New("cannot retain original config YAML scalar")
			}
			for _, target := range targets {
				tokens[target] = configYAMLScalarToken{text[start:end], indent}
			}
		}
		if node.Kind == yaml.MappingNode || node.Kind == yaml.SequenceNode {
			indent = node.Column - 1
		}
		for _, child := range node.Content {
			if err := visit(child, indent); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(source.Root, 0); err != nil {
		return nil, err
	}
	if len(tokens) != len(source.Nodes) {
		return nil, errors.New("original config YAML scalar is outside the source document")
	}
	return tokens, nil
}

func configYAMLNodeEnd(text string, starts []int, node *yaml.Node, indent int) int {
	start := configYAMLOffset(text, starts, node.Line, node.Column)
	if node.Kind == yaml.ScalarNode {
		_, end := configYAMLScalarSpan(text, start, node, indent)
		return end
	}
	if node.Kind == yaml.AliasNode {
		return start + 1 + len(node.Value)
	}
	if node.Kind != yaml.MappingNode && node.Kind != yaml.SequenceNode {
		return -1
	}
	if node.Style&yaml.FlowStyle != 0 {
		end := start
		if len(node.Content) > 0 {
			end = configYAMLNodeEnd(text, starts, node.Content[len(node.Content)-1], node.Column-1)
		} else if opening := strings.IndexAny(text[start:], "[{"); opening >= 0 {
			end = start + opening + 1
		} else {
			return -1
		}
		if end < start {
			return -1
		}
		for end < len(text) {
			if strings.ContainsRune(" \t\r\n", rune(text[end])) {
				end++
				continue
			}
			if text[end] == '#' {
				for end < len(text) && text[end] != '\r' && text[end] != '\n' {
					end++
				}
				continue
			}
			if node.Kind == yaml.MappingNode && text[end] == '}' || node.Kind == yaml.SequenceNode && text[end] == ']' {
				return end + 1
			}
			return -1
		}
		return -1
	}
	boundaryIndent := node.Column - 1
	if (node.Anchor != "" || node.Style&yaml.TaggedStyle != 0) && len(node.Content) > 0 {
		boundaryIndent = node.Content[0].Column - 1
		if node.Kind == yaml.SequenceNode {
			boundaryIndent -= 2
		}
	}
	for _, offset := range starts[node.Line:] {
		end := offset
		for end < len(text) && text[end] != '\r' && text[end] != '\n' {
			end++
		}
		line := text[offset:end]
		trimmed := strings.TrimLeft(line, " ")
		spaces := len(line) - len(trimmed)
		sequenceEntry := strings.HasPrefix(
			trimmed, "-",
		) && (len(trimmed) == 1 || trimmed[1] == ' ' || trimmed[1] == '\t')
		if strings.TrimSpace(line) != "" && (spaces < boundaryIndent || node.Kind == yaml.SequenceNode && spaces == boundaryIndent && !sequenceEntry && !strings.HasPrefix(
			trimmed, "#",
		)) {
			return offset
		}
	}
	return len(text)
}

func configYAMLCollectionEdit(
	text string,
	starts []int,
	before, after *yaml.Node,
	indent int,
	edits *[]configYAMLEdit,
) bool {
	if after.Kind != yaml.MappingNode && after.Kind != yaml.SequenceNode {
		return false
	}
	if before.Kind != yaml.MappingNode && before.Kind != yaml.SequenceNode && before.Kind != yaml.AliasNode {
		return false
	}
	if before.Kind == yaml.MappingNode && before.Column == 1 {
		return false
	}
	start := configYAMLOffset(text, starts, before.Line, before.Column)
	end := configYAMLNodeEnd(text, starts, before, indent)
	if end < start {
		return false
	}
	value := deepCopyNode(after)
	if before.Kind == yaml.AliasNode {
		value.Style |= yaml.FlowStyle
	}
	for leading := value; leading != nil; {
		if leading.Line <= before.Line {
			leading.HeadComment = ""
		}
		if len(leading.Content) == 0 {
			break
		}
		leading = leading.Content[0]
	}
	value.LineComment, value.FootComment = "", ""
	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(value); err != nil {
		_ = encoder.Close()
		return false
	}
	if err := encoder.Close(); err != nil {
		return false
	}
	rendered := strings.TrimSuffix(output.String(), "\n")
	padding := before.Column - 1
	if before.Anchor != "" || before.Style&yaml.TaggedStyle != 0 || before.Kind == yaml.AliasNode {
		padding = indent + 2
	}
	rendered = strings.ReplaceAll(rendered, "\n", "\n"+strings.Repeat(" ", padding))
	if len(value.Content) == 0 && before.Style&yaml.FlowStyle == 0 && before.Anchor == "" && before.Style&yaml.TaggedStyle == 0 && before.Line > 1 {
		headerStart := starts[before.Line-2]
		header := strings.TrimRight(text[headerStart:starts[before.Line-1]], " \t\r\n")
		if strings.HasSuffix(header, ":") {
			start = headerStart + len(header)
			rendered = " " + rendered
		}
	}
	if before.Kind != yaml.AliasNode && before.Style&yaml.FlowStyle == 0 {
		ending := "\n"
		if lineEnd := strings.IndexAny(text[start:], "\r\n"); lineEnd >= 0 {
			offset := start + lineEnd
			if text[offset] == '\r' {
				ending = "\r"
				if offset+1 < len(text) && text[offset+1] == '\n' {
					ending = "\r\n"
				}
			}
		}
		rendered = strings.ReplaceAll(rendered, "\n", ending) + ending
	}
	*edits = append(*edits, configYAMLEdit{start, end, rendered})
	return true
}

func configYAMLNodesEqual(a, b *yaml.Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Kind != b.Kind || a.Tag != b.Tag || a.Value != b.Value || a.Anchor != b.Anchor || len(a.Content) != len(b.Content) {
		return false
	}
	for i := range a.Content {
		if !configYAMLNodesEqual(a.Content[i], b.Content[i]) {
			return false
		}
	}
	return true
}

func configYAMLTokenEdits(
	text string,
	starts []int,
	before, after *yaml.Node,
	indent int,
	sourceTokens map[*yaml.Node]configYAMLScalarToken,
	edits *[]configYAMLEdit,
) bool {
	if before == nil || after == nil {
		return before == after
	}
	if before.Kind != after.Kind || len(before.Content) != len(after.Content) {
		return configYAMLCollectionEdit(text, starts, before, after, indent, edits)
	}
	start := configYAMLOffset(text, starts, before.Line, before.Column)
	if token, exists := sourceTokens[after]; exists && !configYAMLNodesEqual(before, after) {
		_, end := configYAMLScalarSpan(text, start, before, indent)
		if end < start {
			return false
		}
		rendered := token.text
		if token.indent != indent {
			lines := configYAMLLineStarts(rendered)
			for i := len(lines) - 1; i > 0; i-- {
				offset := lines[i]
				spaces := 0
				for offset+spaces < len(rendered) && rendered[offset+spaces] == ' ' {
					spaces++
				}
				if spaces >= token.indent && offset+spaces < len(rendered) && rendered[offset+spaces] != '\r' && rendered[offset+spaces] != '\n' {
					rendered = rendered[:offset] + strings.Repeat(" ", indent) + rendered[offset+token.indent:]
				}
			}
		}
		*edits = append(*edits, configYAMLEdit{start, end, rendered})
		return true
	}
	if before.Anchor != after.Anchor {
		anchor := "&" + before.Anchor
		i := strings.Index(text[start:], anchor)
		if before.Anchor == "" || i < 0 || strings.ContainsAny(text[start:start+i], "\r\n") {
			return false
		}
		*edits = append(*edits, configYAMLEdit{start + i + 1, start + i + len(anchor), after.Anchor})
	}
	if before.Kind == yaml.AliasNode && before.Value != after.Value {
		if start >= len(text) || text[start] != '*' {
			return false
		}
		*edits = append(*edits, configYAMLEdit{start + 1, start + 1 + len(before.Value), after.Value})
	} else if before.Kind == yaml.ScalarNode && (before.Value != after.Value || before.Tag != after.Tag) {
		valueStart, end := configYAMLScalarSpan(text, start, before, indent)
		if valueStart < 0 {
			return false
		}
		value := *after
		value.Anchor, value.HeadComment, value.LineComment, value.FootComment = "", "", "", ""
		if before.Style&yaml.TaggedStyle != 0 {
			value.Style |= yaml.TaggedStyle
		} else {
			value.Style &^= yaml.TaggedStyle
		}
		if before.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
			value.LineComment = after.LineComment
		}
		var output bytes.Buffer
		encoder := yaml.NewEncoder(&output)
		encoder.SetIndent(2)
		if err := encoder.Encode(&value); err != nil {
			_ = encoder.Close()
			return false
		}
		if err := encoder.Close(); err != nil {
			return false
		}
		rendered := strings.TrimSuffix(output.String(), "\n")
		if before.Style&yaml.TaggedStyle != 0 {
			separator := strings.IndexAny(rendered, " \t")
			if !strings.HasPrefix(rendered, "!") || separator < 0 {
				return false
			}
			if before.Tag != after.Tag {
				prefix := text[start:valueStart]
				tagStart := strings.IndexByte(prefix, '!')
				if tagStart < 0 {
					return false
				}
				tagEnd := tagStart
				for tagEnd < len(prefix) && !strings.ContainsRune(" \t\r\n", rune(prefix[tagEnd])) {
					tagEnd++
				}
				*edits = append(*edits, configYAMLEdit{start + tagStart, start + tagEnd, rendered[:separator]})
			}
			rendered = strings.TrimLeft(rendered[separator:], " \t")
		}
		if value.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
			lines := strings.Split(rendered, "\n")
			for i := 1; i < len(lines); i++ {
				lines[i] = strings.Repeat(" ", indent) + lines[i]
			}
			rendered = strings.Join(lines, "\n")
			if end == len(text) && strings.HasSuffix(value.Value, "\n") {
				rendered += "\n"
			}
		}
		if valueStart == end && valueStart > 0 && text[valueStart-1] == ':' {
			rendered = " " + rendered
		}
		*edits = append(*edits, configYAMLEdit{valueStart, end, rendered})
	}
	if before.Kind == yaml.MappingNode || before.Kind == yaml.SequenceNode {
		indent = before.Column - 1
	}
	for i := range before.Content {
		if !configYAMLTokenEdits(text, starts, before.Content[i], after.Content[i], indent, sourceTokens, edits) {
			return false
		}
	}
	return true
}

func configYAMLLineStarts(text string) []int {
	starts := []int{0}
	for i := 0; i < len(text); i++ {
		if text[i] == '\r' {
			if i+1 < len(text) && text[i+1] == '\n' {
				i++
			}
			starts = append(starts, i+1)
		} else if text[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func configYAMLOffset(text string, starts []int, line, column int) int {
	if line < 1 || line > len(starts) {
		return 0
	}
	offset := starts[line-1]
	for i := 1; i < column && offset < len(text); i++ {
		_, size := utf8.DecodeRuneInString(text[offset:])
		offset += size
	}
	return offset
}

func configYAMLScalarSpan(text string, start int, node *yaml.Node, indent int) (int, int) {
	if start >= len(text) {
		return -1, -1
	}
	// Properties precede the scalar token at the node's source position.
	for text[start] == '&' || text[start] == '!' {
		for start < len(text) && !strings.ContainsRune(" \t\r\n", rune(text[start])) {
			start++
		}
		for start < len(text) && strings.ContainsRune(" \t\r\n", rune(text[start])) {
			start++
		}
		if start >= len(text) {
			return -1, -1
		}
	}
	if text[start] == '\'' || text[start] == '"' {
		quote := text[start]
		for i := start + 1; i < len(text); i++ {
			if quote == '"' && text[i] == '\\' {
				i++
			} else if text[i] == quote {
				if quote == '\'' && i+1 < len(text) && text[i+1] == '\'' {
					i++
					continue
				}
				return start, i + 1
			}
		}
		return -1, -1
	}
	if node.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		end := start
		for end < len(text) && text[end] != '\r' && text[end] != '\n' {
			end++
		}
		for next := end; next < len(text); {
			if text[next] == '\r' {
				next++
			}
			if next < len(text) && text[next] == '\n' {
				next++
			}
			if next == len(text) {
				break
			}
			lineEnd := next
			for lineEnd < len(text) && text[lineEnd] != '\r' && text[lineEnd] != '\n' {
				lineEnd++
			}
			line := text[next:lineEnd]
			spaces := len(line) - len(strings.TrimLeft(line, " "))
			if strings.TrimSpace(line) != "" && spaces <= indent {
				break
			}
			end = lineEnd
			next = lineEnd
		}
		return start, end
	}
	end := start
	for end < len(text) {
		c := text[end]
		if c == '\r' || c == '\n' || strings.ContainsRune(",]}", rune(c)) ||
			(c == '#' && (end == start || text[end-1] == ' ' || text[end-1] == '\t')) ||
			(c == ':' && (end+1 == len(text) || strings.ContainsRune(" \t\r\n", rune(text[end+1])))) {
			break
		}
		end++
	}
	end = start + len(strings.TrimRight(text[start:end], " \t"))
	if node.Value != "" {
		matches := func(end int) bool {
			var value yaml.Node
			return yaml.Unmarshal([]byte(text[start:end]), &value) == nil && len(value.Content) == 1 &&
				value.Content[0].Kind == yaml.ScalarNode && value.Content[0].Value == node.Value
		}
		if matches(end) {
			return start, end
		}
		cursor := end
		for cursor < len(text) && text[cursor] != '\r' && text[cursor] != '\n' {
			if text[cursor] == '#' && cursor > start && strings.ContainsRune(" \t", rune(text[cursor-1])) {
				break
			}
			cursor++
		}
		end = start + len(strings.TrimRight(text[start:cursor], " \t"))
		for cursor < len(text) && (text[cursor] == '\r' || text[cursor] == '\n') {
			if text[cursor] == '\r' {
				cursor++
			}
			if cursor < len(text) && text[cursor] == '\n' {
				cursor++
			}
			lineEnd := cursor
			for lineEnd < len(text) && text[lineEnd] != '\r' && text[lineEnd] != '\n' {
				lineEnd++
			}
			line := text[cursor:lineEnd]
			trimmed := strings.TrimLeft(line, " ")
			if strings.TrimSpace(line) != "" {
				if len(line)-len(trimmed) <= indent || strings.HasPrefix(trimmed, "#") {
					break
				}
				end = cursor + len(strings.TrimRight(line, " \t"))
			}
			cursor = lineEnd
		}
		if !matches(end) {
			return -1, -1
		}
	}
	return start, end
}

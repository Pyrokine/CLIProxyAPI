package common

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

const (
	vertexArgumentLimit = 4 << 20
	vertexStreamLimit   = 8 << 20
	vertexArrayIndex    = 1024
	vertexDepth         = 64
	vertexOpenCalls     = 64
)

var (
	errVertexArguments = errors.New("invalid Vertex streaming tool arguments")
	errVertexLimit     = errors.New("the Vertex streaming tool arguments exceeded a resource limit")
	errVertexIdentity  = errors.New("ambiguous Vertex streaming tool call")
	errVertexUnclosed  = errors.New("the Vertex stream ended with incomplete tool arguments")
)

// VertexToolArguments tracks native function-call fragments by candidate and call identity.
// Ordinary function calls stay on the existing translator path.
type VertexToolArguments struct {
	active map[int][]*VertexToolCall
	frame  uint64
	open   int
	bytes  int
}

type VertexToolCall struct {
	Name     string
	ID       string
	Index    int // downstream block or item index
	Complete bool

	frame     uint64
	partIndex int64
	root      *vertexArgument
	last      *vertexArgument
	unclosed  int
	bytes     int
	args      strings.Builder
}

func (c *VertexToolCall) Arguments() string { return c.args.String() }

func (s *VertexToolArguments) NextFrame() { s.frame++ }

// CheckEnd rejects a candidate finish or stream end while a call still expects fragments.
func (s *VertexToolArguments) CheckEnd(index ...int) error {
	if len(index) > 0 {
		if len(s.active[index[0]]) == 0 {
			return nil
		}
	} else if s.open == 0 {
		return nil
	}
	return errVertexUnclosed
}

func vertexField(node gjson.Result, accepts func(gjson.Result) bool, names ...string) gjson.Result {
	if field := GeminiField(node, accepts, names...); field.Exists() {
		return field
	}
	// Retain malformed fields so their existing validation still reports an error.
	for _, name := range names {
		if field := node.Get(name); field.Exists() {
			return field
		}
	}
	return gjson.Result{}
}

// Push returns the native call, whether it started in this part, and its next JSON delta.
// A handled part with no call is an empty separator, not a parameterless tool.
func (s *VertexToolArguments) Push(candidate int, part gjson.Result) (
	call *VertexToolCall,
	started bool,
	delta string,
	handled bool,
	err error,
) {
	fc := GeminiFunctionCall(part)
	if !fc.IsObject() {
		return nil, false, "", false, nil
	}
	args := fc.Get("args")
	fragments := vertexField(fc, gjson.Result.IsArray, "partialArgs", "partial_args")
	flag := vertexField(fc, gjson.Result.IsBool, "willContinue", "will_continue")
	native := (fragments.Exists() && (!fragments.IsArray() || fragments.Get("#").Int() > 0)) ||
		(flag.Exists() && (flag.Type != gjson.False || !args.Exists())) || (fragments.Exists() && !args.Exists())

	name := fc.Get("name").String()
	id := GeminiToolCallID(fc)
	partIndex := int64(-1)
	if p := vertexField(
		part, func(value gjson.Result) bool { return value.Type == gjson.Number }, "partIndex", "index",
	); p.Type == gjson.Number && p.Int() >= 0 && float64(p.Int()) == p.Float() {
		partIndex = p.Int()
	}
	calls := s.active[candidate]
	match := -1
	for i, active := range calls {
		if id != "" && id == active.ID || partIndex >= 0 && partIndex == active.partIndex {
			if match >= 0 || id != "" && active.ID != "" && id != active.ID || name != "" && name != active.Name {
				return nil, false, "", true, errVertexIdentity
			}
			match = i
		}
	}
	// Empty functionCall objects are used between calls and also to close the only active call.
	if !native && match < 0 {
		if name != "" || args.Exists() || id != "" {
			return nil, false, "", false, nil
		}
		if len(calls) == 0 {
			return nil, false, "", true, nil
		}
	}
	if !json.Valid([]byte(fc.Raw)) || (flag.Exists() && flag.Type != gjson.True && flag.Type != gjson.False) ||
		(fragments.Exists() && !fragments.IsArray()) {
		return nil, false, "", true, errVertexArguments
	}
	if len(fragments.Raw)+len(args.Raw)+len(name)+len(id) > vertexArgumentLimit {
		return nil, false, "", true, errVertexLimit
	}
	var chunks []vertexFragment
	var parseErr error
	fragmentBytes := 0
	fragments.ForEach(
		func(_, fragment gjson.Result) bool {
			var value vertexFragment
			if value, parseErr = parseVertexFragment(fragment); parseErr != nil {
				return false
			}
			fragmentBytes += 64 + len(value.path)*32 + len(value.raw)
			if fragmentBytes > vertexArgumentLimit {
				parseErr = errVertexLimit
				return false
			}
			chunks = append(chunks, value)
			return true
		},
	)
	if parseErr != nil {
		return nil, false, "", true, parseErr
	}
	if match < 0 && id == "" {
		best, ambiguous := -1, false
		for i, active := range calls {
			if name != "" && (name != active.Name || active.frame == s.frame) ||
				partIndex >= 0 && active.partIndex >= 0 && partIndex != active.partIndex {
				continue
			}
			score := active.continuationScore(chunks)
			if score < 0 {
				continue
			}
			if score > best {
				match, best, ambiguous = i, score, false
			} else if score == best {
				ambiguous = true
			}
		}
		if ambiguous {
			return nil, false, "", true, errVertexIdentity
		}
	}
	if match < 0 {
		if name == "" {
			return nil, false, "", true, errVertexIdentity
		}
		if s.open >= vertexOpenCalls {
			return nil, false, "", true, errVertexLimit
		}
		call = &VertexToolCall{
			Name: strings.Clone(name), ID: strings.Clone(id), Index: -1, frame: s.frame, partIndex: partIndex,
		}
		if !s.reserve(call, len(name)+len(id)) {
			return nil, false, "", true, errVertexLimit
		}
		started = true
	} else {
		call = calls[match]
		if partIndex >= 0 && call.partIndex < 0 {
			call.partIndex = partIndex
		}
	}

	more := flag.Bool()
	for _, chunk := range chunks {
		if err := call.push(s, chunk); err != nil {
			return nil, false, "", true, err
		}
	}
	if !more && call.unclosed != 0 {
		return nil, false, "", true, errVertexUnclosed
	}
	start := call.args.Len()
	if args.Exists() {
		// A final whole argument object is unambiguous only if there were no partial values.
		if more || call.root != nil || !args.IsObject() {
			return nil, false, "", true, errVertexArguments
		}
		call.args.WriteString(args.Raw)
	} else if call.root != nil {
		if _, err := call.root.emit(&call.args, !more); err != nil {
			return nil, false, "", true, err
		}
	} else if !more {
		call.args.WriteString("{}")
	}
	if call.args.Len() > vertexArgumentLimit {
		return nil, false, "", true, errVertexLimit
	}

	call.Complete = !more
	if call.Complete {
		if !started {
			calls = slices.Delete(calls, match, match+1)
			if len(calls) == 0 {
				delete(s.active, candidate)
			} else {
				s.active[candidate] = calls
			}
			s.open--
		}
		s.bytes -= call.bytes
		call.root, call.last = nil, nil
	} else if started {
		if s.active == nil {
			s.active = make(map[int][]*VertexToolCall)
		}
		s.active[candidate] = append(calls, call)
		s.open++
	}
	return call, started, call.Arguments()[start:], true, nil
}

func (s *VertexToolArguments) reserve(c *VertexToolCall, bytes int) bool {
	if c.bytes+bytes > vertexArgumentLimit || s.bytes+bytes > vertexStreamLimit {
		return false
	}
	c.bytes += bytes
	s.bytes += bytes
	return true
}

type vertexPathStep struct {
	key   string
	index int // -1 denotes an object key
}

type vertexFragment struct {
	path       []vertexPathStep
	raw        string
	kind       byte // double quote for strings, 'v' for other scalars, zero for an end marker
	more       bool
	appendItem bool
}

func parseVertexFragment(fragment gjson.Result) (vertexFragment, error) {
	var f vertexFragment
	if !fragment.IsObject() {
		return f, errVertexArguments
	}
	if field := vertexField(
		fragment, func(value gjson.Result) bool { return value.Type == gjson.String }, "jsonPath", "json_path",
	); field.Exists() {
		var ok bool
		if field.Type != gjson.String {
			return f, errVertexArguments
		}
		path := strings.TrimSpace(field.Str)
		path, f.appendItem = strings.CutSuffix(path, "[]")
		f.path, ok = parseVertexPath(path)
		if !ok || f.appendItem && (len(f.path) == 0 || len(f.path) >= vertexDepth) {
			return f, errVertexArguments
		}
	}
	if flag := vertexField(fragment, gjson.Result.IsBool, "willContinue", "will_continue"); flag.Exists() {
		if flag.Type != gjson.True && flag.Type != gjson.False {
			return f, errVertexArguments
		}
		f.more = flag.Bool()
	}
	for i, value := range []gjson.Result{
		vertexField(
			fragment, func(value gjson.Result) bool { return value.Type == gjson.String }, "stringValue",
			"string_value",
		),
		vertexField(
			fragment, func(value gjson.Result) bool {
				return value.Type == gjson.Number || value.Type == gjson.String
			}, "numberValue", "number_value",
		),
		vertexField(fragment, gjson.Result.IsBool, "boolValue", "bool_value"),
		vertexField(
			fragment, func(value gjson.Result) bool {
				return value.Exists() &&
					(value.Type == gjson.Null || value.Raw == "0" || value.String() == "NULL_VALUE")
			}, "nullValue", "null_value",
		),
	} {
		if !value.Exists() || value.Type == gjson.Null && i != 3 {
			continue
		}
		if f.kind != 0 {
			return f, errVertexArguments
		}
		f.kind = 'v'
		switch i {
		case 0:
			if value.Type != gjson.String || !utf8.ValidString(value.Raw) {
				return f, errVertexArguments
			}
			text, tail, ok := vertexQuotedKey(value.Raw)
			if !ok || tail != "" {
				return f, errVertexArguments
			}
			f.kind, f.raw = '"', text
		case 1:
			number := strings.TrimSpace(value.String())
			if !gjson.Valid(number) || gjson.Parse(number).Type != gjson.Number {
				return f, errVertexArguments
			}
			f.raw = number
		case 2:
			if value.Type != gjson.True && value.Type != gjson.False {
				return f, errVertexArguments
			}
			f.raw = value.Raw
		case 3:
			if value.Type != gjson.Null && value.Raw != "0" && value.String() != "NULL_VALUE" {
				return f, errVertexArguments
			}
			f.raw = "null"
		}
	}
	if f.kind == 0 && f.more {
		f.kind = '"'
	}
	if f.kind != 0 && len(f.path) == 0 || f.more && f.kind != '"' {
		return f, errVertexArguments
	}
	return f, nil
}

func parseVertexPath(path string) ([]vertexPathStep, bool) {
	path = strings.TrimSpace(path)
	if path == "" || path == "$" {
		return nil, true
	}
	rest, valid := strings.CutPrefix(path, "$")
	if !valid || !utf8.ValidString(rest) {
		return nil, false
	}
	var steps []vertexPathStep
	for len(rest) > 0 && len(steps) < vertexDepth {
		var step vertexPathStep
		switch rest[0] {
		case '.':
			rest = rest[1:]
			end := strings.IndexAny(rest, ".[\x00\r\n\t")
			if end < 0 {
				end = len(rest)
			}
			key := rest[:end]
			if key == "" || strings.ContainsAny(key, "]*?") || strings.IndexFunc(
				key, func(c rune) bool { return c < 0x20 },
			) >= 0 {
				return nil, false
			}
			step, rest = vertexPathStep{key: key, index: -1}, rest[end:]
		case '[':
			rest = rest[1:]
			if len(rest) == 0 {
				return nil, false
			}
			if rest[0] == '\'' || rest[0] == '"' {
				key, tail, ok := vertexQuotedKey(rest)
				if !ok || !strings.HasPrefix(tail, "]") {
					return nil, false
				}
				step, rest = vertexPathStep{key: key, index: -1}, tail[1:]
			} else {
				index, tail, closed := strings.Cut(rest, "]")
				n, err := strconv.ParseUint(index, 10, 16)
				if !closed || err != nil || n > vertexArrayIndex || strings.HasPrefix(index, "+") {
					return nil, false
				}
				step, rest = vertexPathStep{index: int(n)}, tail
			}
		default:
			return nil, false
		}
		steps = append(steps, step)
	}
	return steps, len(rest) == 0
}

func vertexQuotedKey(raw string) (string, string, bool) {
	quote := raw[0]
	var key strings.Builder
	for i := 1; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == quote:
			return key.String(), raw[i+1:], true
		case c < 0x20:
			return "", "", false
		case c != '\\':
			key.WriteByte(c)
		default:
			i++
			if i == len(raw) {
				return "", "", false
			}
			c = raw[i]
			switch c {
			case '\'', '"', '/', '\\':
				key.WriteByte(c)
			case 'b', 'f', 'n', 'r', 't':
				key.WriteByte("\b\f\n\r\t"[strings.IndexByte("bfnrt", c)])
			case 'u':
				if i+4 >= len(raw) {
					return "", "", false
				}
				n, err := strconv.ParseUint(raw[i+1:i+5], 16, 16)
				i += 4
				if err != nil {
					return "", "", false
				}
				r := rune(n)
				if utf16.IsSurrogate(r) {
					if i+6 >= len(raw) || raw[i+1:i+3] != `\u` {
						return "", "", false
					}
					low, err := strconv.ParseUint(raw[i+3:i+7], 16, 16)
					i += 6
					r = utf16.DecodeRune(r, rune(low))
					if err != nil || r == utf8.RuneError {
						return "", "", false
					}
				}
				key.WriteRune(r)
			default:
				return "", "", false
			}
		}
	}
	return "", "", false
}

// An open container is never closed speculatively: later frames may add siblings
// or fill earlier array indices. The cursor visits only the uncommitted suffix.
type vertexArgument struct {
	children map[vertexPathStep]*vertexArgument
	keys     []string
	value    strings.Builder
	length   int
	cursor   int
	kind     byte
	more     bool
	started  bool
	prefixed bool
}

func vertexContainerKind(step vertexPathStep) byte {
	if step.index < 0 {
		return '{'
	}
	return '['
}

func (c *VertexToolCall) lookup(path []vertexPathStep) *vertexArgument {
	arg := c.root
	for _, step := range path {
		if arg == nil {
			break
		}
		arg = arg.children[step]
	}
	return arg
}

// Vertex addresses both the next array item and the unfinished last string with [].
func (arg *vertexArgument) appendSlot() int {
	if arg == nil {
		return 0
	}
	if last := arg.children[vertexPathStep{index: arg.length - 1}]; last != nil && last.more {
		return arg.length - 1
	}
	return arg.length
}

func (c *VertexToolCall) continuationScore(chunks []vertexFragment) int {
	score := 0
	for _, f := range chunks {
		arg := c.root
		for _, step := range f.path {
			if arg == nil {
				break
			}
			if arg.kind != vertexContainerKind(step) {
				return -1
			}
			arg = arg.children[step]
		}
		if f.appendItem && arg != nil {
			if arg.kind != '[' {
				return -1
			}
			arg = arg.children[vertexPathStep{index: arg.appendSlot()}]
		}
		if len(f.path) == 0 {
			arg = c.last
		}
		if arg != nil {
			if arg.kind == '"' && arg.more && (f.kind == 0 || f.kind == '"') {
				score++
			} else if f.kind != 0 {
				return -1
			}
		}
	}
	return score
}

func (c *VertexToolCall) push(s *VertexToolArguments, f vertexFragment) error {
	if f.appendItem {
		array := c.lookup(f.path)
		if array != nil && array.kind != '[' {
			return errVertexArguments
		}
		slot := array.appendSlot()
		if slot > vertexArrayIndex && f.kind != 0 {
			return errVertexLimit
		}
		f.path = append(f.path, vertexPathStep{index: slot})
	}
	if f.kind == 0 {
		arg := c.last
		if len(f.path) > 0 {
			arg = c.lookup(f.path)
		}
		if arg != nil && arg.kind == '"' && arg.more {
			arg.more = false
			c.unclosed--
		}
		return nil
	}
	if c.root == nil {
		c.root = &vertexArgument{kind: vertexContainerKind(f.path[0])}
	}
	arg := c.root
	for i, step := range f.path {
		if arg.kind != vertexContainerKind(step) {
			return errVertexArguments
		}
		next := arg.children[step]
		if next == nil {
			if !s.reserve(c, len(step.key)+128) {
				return errVertexLimit
			}
			kind := f.kind
			if i+1 < len(f.path) {
				kind = vertexContainerKind(f.path[i+1])
			}
			next = &vertexArgument{kind: kind, more: kind == '"'}
			if next.more {
				c.unclosed++
			}
			if arg.children == nil {
				arg.children = make(map[vertexPathStep]*vertexArgument)
			}
			step.key = strings.Clone(step.key)
			arg.children[step] = next
			if step.index < 0 {
				arg.keys = append(arg.keys, step.key)
				arg.length++
			} else {
				arg.length = max(arg.length, step.index+1)
			}
		} else if i+1 == len(f.path) && (next.kind != '"' || f.kind != '"' || !next.more) {
			return errVertexArguments
		}
		arg = next
	}
	value := f.raw
	if f.kind == '"' {
		escaped, _ := json.Marshal(f.raw)
		value = string(escaped[1 : len(escaped)-1])
		arg.more = f.more
		if !arg.more {
			c.unclosed--
		}
		c.last = arg
	}
	if !s.reserve(c, len(value)) {
		return errVertexLimit
	}
	arg.value.WriteString(value)
	return nil
}

func (arg *vertexArgument) emit(out *strings.Builder, final bool) (bool, error) {
	switch arg.kind {
	case 'v':
		out.WriteString(arg.value.String())
	case '"':
		if !arg.started {
			out.WriteByte('"')
			arg.started = true
		}
		out.WriteString(arg.value.String()[arg.cursor:])
		arg.cursor = arg.value.Len()
		if arg.more {
			return false, nil
		}
		out.WriteByte('"')
	case '{', '[':
		if !arg.started {
			out.WriteByte(arg.kind)
			arg.started = true
		}
		for arg.cursor < arg.length {
			step := vertexPathStep{index: arg.cursor}
			if arg.kind == '{' {
				step = vertexPathStep{key: arg.keys[arg.cursor], index: -1}
			}
			child := arg.children[step]
			if child == nil && !final {
				return false, nil
			}
			if !arg.prefixed {
				if arg.cursor > 0 {
					out.WriteByte(',')
				}
				if arg.kind == '{' {
					key, _ := json.Marshal(step.key)
					out.Write(key)
					out.WriteByte(':')
				}
				arg.prefixed = true
			}
			if child == nil {
				out.WriteString("null")
			} else if complete, err := child.emit(out, final); !complete || err != nil {
				return false, err
			}
			if out.Len() > vertexArgumentLimit {
				return false, errVertexLimit
			}
			arg.cursor++
			arg.prefixed = false
		}
		if !final {
			return false, nil
		}
		if arg.kind == '{' {
			out.WriteByte('}')
		} else {
			out.WriteByte(']')
		}
	}
	if out.Len() > vertexArgumentLimit {
		return false, errVertexLimit
	}
	return true, nil
}

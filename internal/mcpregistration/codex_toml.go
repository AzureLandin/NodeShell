package mcpregistration

import (
	"fmt"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

var (
	errInvalidCodex = fmt.Errorf("%w: invalid Codex TOML", ErrInvalidConfig)
	errUnsafeCodex  = fmt.Errorf("%w: cannot safely update the Codex nodeshell entry; use manual configuration", ErrInvalidConfig)
)

func parseCodexEntry(text string) (map[string]any, error) {
	var root map[string]any
	if err := toml.Unmarshal([]byte(text), &root); err != nil {
		return nil, errInvalidCodex
	}
	servers, exists := root["mcp_servers"]
	if !exists {
		return nil, nil
	}
	group, ok := servers.(map[string]any)
	if !ok {
		return nil, errUnsafeCodex
	}
	value, exists := group["nodeshell"]
	if !exists {
		return nil, nil
	}
	entry, ok := value.(map[string]any)
	if !ok {
		return nil, errUnsafeCodex
	}
	return entry, nil
}

func detectCodex(text string, spec LaunchSpec) (registered, stale bool, err error) {
	entry, err := parseCodexEntry(text)
	if err != nil || entry == nil {
		return false, false, err
	}
	registered, stale = detectMcpServers(entry, spec)
	return registered, stale, nil
}

func mergeCodexTOML(text string, spec LaunchSpec) (string, error) {
	entry, err := parseCodexEntry(text)
	if err != nil {
		return "", err
	}
	eol := detectEOL(text)
	edits, headerEnd, err := codexEdits(text, spec, eol)
	if err != nil {
		return "", err
	}
	if headerEnd < 0 {
		if _, exists := entry["command"]; exists {
			return "", errUnsafeCodex
		}
		if _, exists := entry["args"]; exists {
			return "", errUnsafeCodex
		}
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += eol
		}
		if strings.TrimSpace(text) != "" {
			text += eol
		}
		text += renderCodexBlock(spec, eol)
	} else {
		for i := len(edits) - 1; i >= 0; i-- {
			e := edits[i]
			text = text[:e.start] + e.text + text[e.end:]
		}
		var missing string
		if _, exists := entry["command"]; !exists {
			missing += "command = " + tomlQuote(spec.Command) + eol
		}
		if _, exists := entry["args"]; !exists {
			missing += "args = " + tomlArgs(spec.Args) + eol
		}
		if missing != "" {
			if text[headerEnd-1] != '\n' {
				missing = eol + missing
			}
			text = text[:headerEnd] + missing + text[headerEnd:]
		}
		if !strings.HasSuffix(text, "\n") {
			text += eol
		}
	}

	merged, err := parseCodexEntry(text)
	args, ok := stringArgs(merged["args"])
	if err != nil || merged["command"] != spec.Command || !ok || !slices.Equal(args, spec.Args) {
		return "", errUnsafeCodex
	}
	return text, nil
}

type codexEdit struct {
	start, end int
	text       string
}

// Use the TOML parser's expressions for boundaries, rather than treating
// newlines or brackets inside strings and arrays as syntactic delimiters.
func codexEdits(text string, spec LaunchSpec, eol string) ([]codexEdit, int, error) {
	var parser unstable.Parser
	parser.KeepComments = true
	parser.Reset([]byte(text))
	var edits []codexEdit
	var pending *codexEdit
	headerEnd, inTable := -1, false
	finish := func(end int) {
		if pending != nil {
			pending.end = pending.start + len(strings.TrimRight(text[pending.start:end], " \t\r\n"))
			pending = nil
		}
	}
	for parser.NextExpression() {
		node := parser.Expression()
		var keys []string
		var first, last unstable.Range
		if node.Kind == unstable.Comment {
			first = node.Raw
		} else {
			for it := node.Key(); it.Next(); {
				last = it.Node().Raw
				if len(keys) == 0 {
					first = last
				}
				keys = append(keys, string(it.Node().Data))
			}
		}
		line := strings.LastIndexByte(text[:first.Offset], '\n') + 1
		finish(line)
		switch node.Kind {
		case unstable.Table, unstable.ArrayTable:
			inTable = node.Kind == unstable.Table && slices.Equal(keys, []string{"mcp_servers", "nodeshell"})
			if inTable {
				headerEnd = len(text)
				if end := strings.IndexByte(text[line:], '\n'); end >= 0 {
					headerEnd = line + end + 1
				}
			}
		case unstable.KeyValue:
			if !inTable || (keys[0] != "command" && keys[0] != "args") {
				continue
			}
			if len(keys) != 1 {
				return nil, -1, errUnsafeCodex
			}
			start := int(last.Offset + last.Length)
			start += strings.IndexByte(text[start:], '=') + 1
			start += len(text[start:]) - len(strings.TrimLeft(text[start:], " \t"))
			value := tomlQuote(spec.Command)
			if keys[0] == "args" {
				value = tomlArgs(spec.Args)
			}
			var comments []string
			collectValueComments(node.Value(), &comments)
			// Comments inside a replaced array become standalone comments above
			// the assignment; any trailing inline comment stays on the same line.
			if len(comments) != 0 {
				indent := text[line:first.Offset]
				edits = append(edits, codexEdit{line, line, indent + strings.Join(comments, eol+indent) + eol})
			}
			edits = append(edits, codexEdit{start: start, text: value})
			pending = &edits[len(edits)-1]
			if comment := node.Next(); comment != nil && comment.Kind == unstable.Comment {
				finish(int(comment.Raw.Offset))
			}
		}
	}
	if parser.Error() != nil {
		return nil, -1, errInvalidCodex
	}
	finish(len(text))
	return edits, headerEnd, nil
}

func collectValueComments(node *unstable.Node, comments *[]string) {
	if node.Kind == unstable.Comment {
		*comments = append(*comments, string(node.Data))
	}
	for children := node.Children(); children.Next(); {
		child := children.Node()
		if child.Kind == unstable.KeyValue {
			collectValueComments(child.Value(), comments)
		} else {
			collectValueComments(child, comments)
		}
	}
}

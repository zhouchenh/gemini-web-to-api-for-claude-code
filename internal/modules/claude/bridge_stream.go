package claude

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

var bridgeContentHeaderRe = regexp.MustCompile(`^\{\s*"content"\s*:\s*"`)

// bridgeStreamExtractor pulls decoded characters out of a streaming tool-bridge
// {"content": "..."} envelope without emitting JSON syntax or partial escapes.
// Non-"content" envelopes (e.g. {"tool_calls": ...}) never emit text.
type bridgeStreamExtractor struct {
	raw     strings.Builder
	emitted string
}

func (b *bridgeStreamExtractor) add(delta string) string {
	b.raw.WriteString(delta)
	raw := strings.TrimLeft(b.raw.String(), " \t\r\n")
	// Strip opening ```json fence if present; if only backticks so far, hold.
	if strings.HasPrefix(raw, "`") {
		trimmedBackticks := strings.TrimLeft(raw, "`")
		if strings.TrimSpace(trimmedBackticks) == "" {
			return ""
		}
		raw = strings.TrimLeft(trimmedBackticks, " \t\r\n")
		if raw == "json" {
			return ""
		}
		raw = strings.TrimPrefix(raw, "json")
		raw = strings.TrimLeft(raw, " \t\r\n")
	}
	loc := bridgeContentHeaderRe.FindStringIndex(raw)
	if loc == nil {
		return ""
	}
	body := raw[loc[1]:]

	// Scan complete escape / UTF-8 character boundaries only.
	safe := 0
	for i := 0; i < len(body); {
		c := body[i]
		if c == '"' {
			safe = i
			break
		}
		if c == '\\' {
			if i+2 > len(body) {
				safe = i
				break
			}
			if body[i+1] == 'u' {
				if i+6 > len(body) {
					safe = i
					break
				}
				// Avoid splitting a UTF-16 surrogate pair across chunks.
				if isHighSurrogateHex(body[i+2 : i+6]) {
					if i+12 > len(body) || body[i+6] != '\\' || body[i+7] != 'u' {
						safe = i
						break
					}
					safe = i + 12
					i += 12
					continue
				}
				safe = i + 6
				i += 6
				continue
			}
			safe = i + 2
			i += 2
			continue
		}
		// Advance one full UTF-8 rune.
		_, w := utf8.DecodeRuneInString(body[i:])
		if w <= 0 {
			w = 1
		}
		if i+w > len(body) {
			safe = i
			break
		}
		safe = i + w
		i += w
	}

	seg := body[:safe]
	for len(seg) > 0 && !utf8.ValidString(seg) {
		seg = seg[:len(seg)-1]
	}
	var decoded string
	if err := json.Unmarshal([]byte(`"`+string(seg)+`"`), &decoded); err != nil {
		return ""
	}
	decoded = strings.TrimLeft(decoded, " \t\r\n")
	if !strings.HasPrefix(decoded, b.emitted) {
		return ""
	}
	fresh := decoded[len(b.emitted):]
	b.emitted = decoded
	return fresh
}

func isHighSurrogateHex(h string) bool {
	if len(h) != 4 {
		return false
	}
	v := 0
	for _, c := range h {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= int(c - '0')
		case c >= 'a' && c <= 'f':
			v |= int(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= int(c-'A') + 10
		default:
			return false
		}
	}
	return v >= 0xD800 && v <= 0xDBFF
}

func commonPrefixLen(a, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	for i > 0 && i < len(a) && !utf8.RuneStart(a[i]) {
		i--
	}
	return i
}

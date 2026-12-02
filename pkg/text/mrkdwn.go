package text

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	headingLineRegex = regexp.MustCompile(`^\s{0,3}#{1,6}[ \t]+(.+?)(?:[ \t]+#+)?[ \t]*$`)
	quoteLineRegex   = regexp.MustCompile(`^(\s*(?:>[ \t]*)+)(.*)$`)
	listLineRegex    = regexp.MustCompile(`^(\s*(?:[-*+]|–|—|\d+[.)])[ \t]+)(.*)$`)
	hrLineRegex      = regexp.MustCompile(`^\s{0,3}(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,}|(?:_[ \t]*){3,})$`)
	fenceLineRegex   = regexp.MustCompile("^\\s{0,3}(`{3,}|~{3,})(.*)$")

	linkLabelReplacer = strings.NewReplacer(">", "&gt;")
	linkURLReplacer   = strings.NewReplacer("|", "%7C", ">", "%3E")
)

// MarkdownToMrkdwn converts Markdown into Slack mrkdwn while preserving every
// single line break, blank line, list prefix (including en-dash "– "),
// blockquote line, code span, Slack token (<@U...>, <!here>, <url|label>),
// and bare URL.
func MarkdownToMrkdwn(input string) string {
	normalized := strings.ReplaceAll(input, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	lines := strings.Split(normalized, "\n")
	out := make([]string, 0, len(lines))

	inFence := false
	var fenceChar byte
	var fenceLen int

	for _, line := range lines {
		if inFence {
			if isClosingFence(line, fenceChar, fenceLen) {
				out = append(out, "```")
				inFence = false
				fenceChar = 0
				fenceLen = 0
			} else {
				out = append(out, line)
			}
			continue
		}

		if m := fenceLineRegex.FindStringSubmatch(line); m != nil {
			marker := m[1]
			info := m[2]
			if marker[0] != '`' || !strings.ContainsRune(info, '`') {
				inFence = true
				fenceChar = marker[0]
				fenceLen = len(marker)
				out = append(out, "```")
				continue
			}
		}

		out = append(out, convertMarkdownLine(line))
	}

	return strings.Join(out, "\n")
}

func isClosingFence(line string, fenceChar byte, minLen int) bool {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return false
	}
	trimmed = strings.TrimRight(trimmed, " \t")
	if len(trimmed) < minLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != fenceChar {
			return false
		}
	}
	return true
}

func convertMarkdownLine(line string) string {
	if hrLineRegex.MatchString(line) {
		return line
	}

	if m := headingLineRegex.FindStringSubmatch(line); m != nil {
		converted := convertInlineMarkdown(strings.TrimSpace(m[1]))
		if converted == "" {
			return ""
		}
		if isSingleBoldSpan(converted) {
			return converted
		}
		return "*" + converted + "*"
	}

	if m := quoteLineRegex.FindStringSubmatch(line); m != nil {
		return m[1] + convertInlineMarkdown(m[2])
	}

	if m := listLineRegex.FindStringSubmatch(line); m != nil {
		return m[1] + convertInlineMarkdown(m[2])
	}

	return convertInlineMarkdown(line)
}

func isSingleBoldSpan(s string) bool {
	if len(s) < 3 || !strings.HasPrefix(s, "*") || !strings.HasSuffix(s, "*") {
		return false
	}
	return !strings.Contains(s[1:len(s)-1], "*")
}

func convertInlineMarkdown(s string) string {
	var b strings.Builder
	b.Grow(len(s))

	i := 0
	for i < len(s) {
		// 1. Backtick code spans (`...`, ``...``, ...).
		if s[i] == '`' {
			tickLen := countRepeatedByte(s, i, '`')
			if end := findClosingBackticks(s, i+tickLen, tickLen); end != -1 {
				b.WriteString(s[i : end+tickLen])
				i = end + tickLen
				continue
			}
			b.WriteString(s[i : i+tickLen])
			i += tickLen
			continue
		}

		// 2. Existing Slack tokens (<http://...>, <https://...>, <mailto:...>, <@U...>, <@W...>, <#C...>, <#G...>, <!...>).
		if s[i] == '<' {
			if end, ok := matchSlackToken(s, i); ok {
				b.WriteString(s[i:end])
				i = end
				continue
			}
		}

		// 3. Bare URLs (http://..., https://...).
		if (strings.HasPrefix(s[i:], "http://") || strings.HasPrefix(s[i:], "https://")) && isURLBoundaryBefore(s, i) {
			end := scanBareURL(s, i)
			b.WriteString(s[i:end])
			i = end
			continue
		}

		// 4. Markdown links/images [label](url) / ![alt](url).
		if s[i] == '[' || (s[i] == '!' && i+1 < len(s) && s[i+1] == '[') {
			if rendered, nextIdx, ok := parseMarkdownLink(s, i); ok {
				b.WriteString(rendered)
				i = nextIdx
				continue
			}
		}

		// 5-9. Emphasis and strikethrough.
		if s[i] == '*' {
			runLen := countRepeatedByte(s, i, '*')

			// 5. ***text*** -> *_converted_*
			if runLen == 3 && isOpenFlanking(s, i, 3, '*') {
				if closeIdx := findClosingDelimiter(s, i+3, "***"); closeIdx != -1 {
					inner := convertInlineMarkdown(s[i+3 : closeIdx])
					b.WriteString("*_")
					b.WriteString(inner)
					b.WriteString("_*")
					i = closeIdx + 3
					continue
				}
			}

			// 6. **text** -> *converted*
			if runLen == 2 && isOpenFlanking(s, i, 2, '*') {
				if closeIdx := findClosingDelimiter(s, i+2, "**"); closeIdx != -1 {
					inner := convertInlineMarkdown(s[i+2 : closeIdx])
					b.WriteByte('*')
					b.WriteString(inner)
					b.WriteByte('*')
					i = closeIdx + 2
					continue
				}
			}

			// 8. *text* -> _converted_
			if runLen == 1 && isOpenFlanking(s, i, 1, '*') && !isIntraWordAlnum(s, i, 1) {
				if closeIdx := findClosingDelimiter(s, i+1, "*"); closeIdx != -1 {
					inner := convertInlineMarkdown(s[i+1 : closeIdx])
					b.WriteByte('_')
					b.WriteString(inner)
					b.WriteByte('_')
					i = closeIdx + 1
					continue
				}
			}

			// Unmatched run of '*' is emitted literally as a unit so a failed '**'
			// does not leak its second '*' as an italic opener.
			b.WriteString(s[i : i+runLen])
			i += runLen
			continue
		}

		// 7. __text__ -> *converted*
		if s[i] == '_' {
			runLen := countRepeatedByte(s, i, '_')
			if runLen == 2 && isWordBoundaryBefore(s, i) && isOpenFlanking(s, i, 2, '_') {
				if closeIdx := findClosingDelimiter(s, i+2, "__"); closeIdx != -1 {
					inner := convertInlineMarkdown(s[i+2 : closeIdx])
					b.WriteByte('*')
					b.WriteString(inner)
					b.WriteByte('*')
					i = closeIdx + 2
					continue
				}
			}
			b.WriteString(s[i : i+runLen])
			i += runLen
			continue
		}

		// 9. ~~text~~ -> ~converted~
		if s[i] == '~' {
			runLen := countRepeatedByte(s, i, '~')
			if runLen == 2 && isOpenFlanking(s, i, 2, '~') {
				if closeIdx := findClosingDelimiter(s, i+2, "~~"); closeIdx != -1 {
					inner := convertInlineMarkdown(s[i+2 : closeIdx])
					b.WriteByte('~')
					b.WriteString(inner)
					b.WriteByte('~')
					i = closeIdx + 2
					continue
				}
			}
			b.WriteString(s[i : i+runLen])
			i += runLen
			continue
		}

		_, size := utf8.DecodeRuneInString(s[i:])
		b.WriteString(s[i : i+size])
		i += size
	}

	return b.String()
}

func countRepeatedByte(s string, start int, ch byte) int {
	n := 0
	for start+n < len(s) && s[start+n] == ch {
		n++
	}
	return n
}

func findClosingBackticks(s string, start, tickLen int) int {
	i := start
	for i < len(s) {
		if s[i] == '`' {
			n := countRepeatedByte(s, i, '`')
			if n == tickLen {
				return i
			}
			i += n
			continue
		}
		i++
	}
	return -1
}

func matchSlackToken(s string, start int) (int, bool) {
	if start >= len(s) || s[start] != '<' {
		return 0, false
	}
	closeRel := strings.IndexByte(s[start+1:], '>')
	if closeRel == -1 {
		return 0, false
	}
	inner := s[start+1 : start+1+closeRel]
	if inner == "" || strings.ContainsAny(inner, "<\n\r") {
		return 0, false
	}

	target := inner
	if pipe := strings.IndexByte(inner, '|'); pipe != -1 {
		target = inner[:pipe]
	}

	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "mailto:") {
		if strings.ContainsAny(target, " \t") {
			return 0, false
		}
		return start + 1 + closeRel + 1, true
	}

	if (strings.HasPrefix(target, "@U") || strings.HasPrefix(target, "@W") ||
		strings.HasPrefix(target, "#C") || strings.HasPrefix(target, "#G") ||
		strings.HasPrefix(target, "!")) && len(target) > 1 && !strings.ContainsAny(target, " \t") {
		return start + 1 + closeRel + 1, true
	}

	return 0, false
}

func isURLBoundaryBefore(s string, idx int) bool {
	if idx == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s[:idx])
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

func scanBareURL(s string, start int) int {
	i := start
	parenDepth := 0
	for i < len(s) {
		ch := s[i]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '<' || ch == '>' || ch == '"' || ch == '\'' || ch == '`' {
			break
		}
		if ch == '(' {
			parenDepth++
		} else if ch == ')' {
			if parenDepth == 0 {
				break
			}
			parenDepth--
		}
		i++
	}
	for i > start {
		switch s[i-1] {
		case '.', ',', ';', ':', '!', '?', ']':
			i--
		default:
			return i
		}
	}
	return i
}

func parseMarkdownLink(s string, start int) (string, int, bool) {
	openBracket := start
	if s[start] == '!' {
		openBracket = start + 1
	}
	if openBracket >= len(s) || s[openBracket] != '[' {
		return "", 0, false
	}

	closeBracket := findMatchingBracket(s, openBracket)
	if closeBracket == -1 || closeBracket+1 >= len(s) || s[closeBracket+1] != '(' {
		return "", 0, false
	}

	dest, closeParen, ok := parseLinkDestination(s, closeBracket+1)
	if !ok {
		return "", 0, false
	}

	lower := strings.ToLower(dest)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "mailto:") {
		return "", 0, false
	}

	label := s[openBracket+1 : closeBracket]
	convertedLabel := linkLabelReplacer.Replace(convertInlineMarkdown(label))
	escapedURL := linkURLReplacer.Replace(dest)

	if convertedLabel == "" || convertedLabel == escapedURL {
		return "<" + escapedURL + ">", closeParen + 1, true
	}
	return "<" + escapedURL + "|" + convertedLabel + ">", closeParen + 1, true
}

func findMatchingBracket(s string, openIdx int) int {
	depth := 0
	i := openIdx
	for i < len(s) {
		switch s[i] {
		case '`':
			tickLen := countRepeatedByte(s, i, '`')
			if end := findClosingBackticks(s, i+tickLen, tickLen); end != -1 {
				i = end + tickLen
				continue
			}
			i += tickLen
		case '[':
			depth++
			i++
		case ']':
			depth--
			if depth == 0 {
				return i
			}
			i++
		default:
			i++
		}
	}
	return -1
}

func parseLinkDestination(s string, openParen int) (string, int, bool) {
	i := openParen + 1
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i >= len(s) {
		return "", 0, false
	}

	var dest string
	if s[i] == '<' {
		closeAngle := strings.IndexByte(s[i+1:], '>')
		if closeAngle == -1 {
			return "", 0, false
		}
		dest = s[i+1 : i+1+closeAngle]
		i = i + 1 + closeAngle + 1
	} else {
		destStart := i
		parenDepth := 0
		for i < len(s) {
			ch := s[i]
			if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
				break
			}
			if ch == '(' {
				parenDepth++
			} else if ch == ')' {
				if parenDepth == 0 {
					break
				}
				parenDepth--
			}
			i++
		}
		if parenDepth != 0 {
			return "", 0, false
		}
		dest = s[destStart:i]
	}

	if dest == "" {
		return "", 0, false
	}

	// Skip optional whitespace and optional title ("..." or '...').
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i < len(s) && (s[i] == '"' || s[i] == '\'') {
		quote := s[i]
		i++
		for i < len(s) && s[i] != quote {
			if s[i] == '\\' && i+1 < len(s) {
				i += 2
				continue
			}
			i++
		}
		if i >= len(s) {
			return "", 0, false
		}
		i++
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
	}

	if i >= len(s) || s[i] != ')' {
		return "", 0, false
	}
	return dest, i, true
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func isWordBoundaryBefore(s string, idx int) bool {
	if idx == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s[:idx])
	return !isWordRune(r)
}

func isWordBoundaryAfter(s string, idx int) bool {
	if idx >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[idx:])
	return !isWordRune(r)
}

func isOpenFlanking(s string, idx, dLen int, delimByte byte) bool {
	after := idx + dLen
	if after >= len(s) {
		return false
	}
	if s[after] == delimByte {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s[after:])
	return !unicode.IsSpace(r)
}

func isCloseFlanking(s string, idx, dLen int, delimByte byte) bool {
	if idx <= 0 {
		return false
	}
	after := idx + dLen
	if after < len(s) && s[after] == delimByte {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(s[:idx])
	return !unicode.IsSpace(r)
}

func isIntraWordAlnum(s string, idx, dLen int) bool {
	if idx == 0 || idx+dLen >= len(s) {
		return false
	}
	prev, _ := utf8.DecodeLastRuneInString(s[:idx])
	next, _ := utf8.DecodeRuneInString(s[idx+dLen:])
	return (unicode.IsLetter(prev) || unicode.IsDigit(prev)) && (unicode.IsLetter(next) || unicode.IsDigit(next))
}

func findClosingDelimiter(s string, start int, delim string) int {
	delimByte := delim[0]
	inSingleStar := false
	inDoubleStar := false

	i := start
	for i < len(s) {
		// Skip code spans atomically so delimiters inside `...` are ignored.
		if s[i] == '`' {
			tickLen := countRepeatedByte(s, i, '`')
			if end := findClosingBackticks(s, i+tickLen, tickLen); end != -1 {
				i = end + tickLen
				continue
			}
			i += tickLen
			continue
		}

		// Skip existing Slack tokens (<url|label>, <@U...>, ...).
		if s[i] == '<' {
			if end, ok := matchSlackToken(s, i); ok {
				i = end
				continue
			}
		}

		// Skip valid Markdown links/images so __ or * inside URLs does not close early.
		if s[i] == '[' || (s[i] == '!' && i+1 < len(s) && s[i+1] == '[') {
			if _, nextIdx, ok := parseMarkdownLink(s, i); ok {
				i = nextIdx
				continue
			}
		}

		if s[i] == delimByte {
			runLen := countRepeatedByte(s, i, delimByte)
			switch delim {
			case "***":
				if runLen == 3 && isCloseFlanking(s, i, 3, '*') && i > start {
					return i
				}
			case "**":
				// Handle **a *b*** where an inner single '*' closes right before '**'.
				if runLen == 3 && inSingleStar && isCloseFlanking(s, i+1, 2, '*') && i+1 > start {
					return i + 1
				}
				if runLen == 2 && isCloseFlanking(s, i, 2, '*') && i > start {
					return i
				}
				if runLen == 1 {
					if inSingleStar && isCloseFlanking(s, i, 1, '*') && !isIntraWordAlnum(s, i, 1) {
						inSingleStar = false
					} else if !inSingleStar && isOpenFlanking(s, i, 1, '*') && !isIntraWordAlnum(s, i, 1) {
						inSingleStar = true
					}
				}
			case "*":
				// Handle *a **b*** where an inner **b** closes right before '*'.
				if runLen == 3 && inDoubleStar && isCloseFlanking(s, i+2, 1, '*') && i+2 > start {
					return i + 2
				}
				if runLen == 1 && isCloseFlanking(s, i, 1, '*') && !isIntraWordAlnum(s, i, 1) && i > start {
					return i
				}
				if runLen == 2 {
					if inDoubleStar && isCloseFlanking(s, i, 2, '*') {
						inDoubleStar = false
					} else if !inDoubleStar && isOpenFlanking(s, i, 2, '*') {
						inDoubleStar = true
					}
				}
			case "__":
				if runLen == 2 && isCloseFlanking(s, i, 2, '_') && isWordBoundaryAfter(s, i+2) && i > start {
					return i
				}
			case "~~":
				if runLen == 2 && isCloseFlanking(s, i, 2, '~') && i > start {
					return i
				}
			}
			i += runLen
			continue
		}

		i++
	}

	return -1
}

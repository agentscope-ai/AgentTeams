package db

import "strings"

// splitStatements splits one migration file into executable SQL statements.
//
// Migration files are usually a single statement, but a file may legitimately
// hold several (branch-local 0040 widens seven tables). The migrator runs
// every statement of a file inside the same transaction so that a
// multi-statement file stays atomic on dialects that reject multi-statement
// ExecContext (MySQL 8 without multiStatements=true). Semicolons inside
// quoted identifiers/strings and comments never split.
func splitStatements(text string) []string {
	var out []string
	var b strings.Builder
	const (
		normal = iota
		single
		double
		backtick
		lineComment
		blockComment
	)
	state := normal
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		next := rune(0)
		if i+1 < len(runes) {
			next = runes[i+1]
		}
		switch state {
		case normal:
			switch {
			case c == '-' && next == '-':
				state = lineComment
				i++
			case c == '#':
				state = lineComment
			case c == '/' && next == '*':
				state = blockComment
				i++
			case c == '\'':
				state = single
				b.WriteRune(c)
			case c == '"':
				state = double
				b.WriteRune(c)
			case c == '\u0060':
				state = backtick
				b.WriteRune(c)
			case c == ';':
				if s := strings.TrimSpace(b.String()); s != "" {
					out = append(out, s)
				}
				b.Reset()
			default:
				b.WriteRune(c)
			}
		case single:
			b.WriteRune(c)
			if c == '\'' {
				if next == '\'' { // doubled quote escape
					b.WriteRune(next)
					i++
				} else {
					state = normal
				}
			}
		case double:
			b.WriteRune(c)
			if c == '"' {
				if next == '"' {
					b.WriteRune(next)
					i++
				} else {
					state = normal
				}
			}
		case backtick:
			b.WriteRune(c)
			if c == '\u0060' {
				state = normal
			}
		case lineComment:
			if c == '\n' {
				state = normal
				b.WriteRune(' ')
			}
		case blockComment:
			if c == '*' && next == '/' {
				state = normal
				b.WriteRune(' ')
				i++
			}
		}
	}
	if s := strings.TrimSpace(b.String()); s != "" {
		out = append(out, s)
	}
	return out
}

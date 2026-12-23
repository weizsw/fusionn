package subtitlellm

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Cue roles (CONTEXT.md). A cue is classified once from its own source lines,
// never from placement (Top, Alignment, Position).
const (
	RoleOrdinary   = "普通"
	RoleDialogue   = "对白"
	RoleLyric      = "歌词"
	RoleMixedLyric = "混合歌词与台词"
)

// speakerMarks are the dashes that open a speaker's line.
const speakerMarks = "-－–—"

// speakerMarkText reports whether a line starts a speaker turn and returns the
// text after the mark. A mark is a leading dash, an optional space, and then
// text that is neither another mark nor a digit: "-5", "--", "——好" stay text.
// It is the one line rule shared by the loader, render, recheck, split and
// screen planning.
func speakerMarkText(line string) (string, bool) {
	line = strings.TrimLeft(line, " \t\u3000")
	mark, size := utf8.DecodeRuneInString(line)
	if line == "" || !strings.ContainsRune(speakerMarks, mark) {
		return line, false
	}
	rest := line[size:]
	spaced := strings.HasPrefix(rest, " ")
	if spaced {
		rest = rest[1:]
	}
	next, _ := utf8.DecodeRuneInString(rest)
	if rest == "" || strings.ContainsRune(speakerMarks, next) || (!spaced && unicode.IsDigit(next)) {
		return line, false
	}
	return rest, true
}

// lineIsSpeaker reports whether a source line opens a speaker turn.
func lineIsSpeaker(line string) bool {
	_, ok := speakerMarkText(line)
	return ok
}

// hasMusicSymbol reports a music symbol anywhere on the text.
func hasMusicSymbol(text string) bool {
	return strings.ContainsAny(text, "♪♫")
}

// cueSpeakerCount makes a cue MultiSpeaker when two or more source lines are
// speaker lines, or when a two-line cue marks only its second line (the first
// speaker omitted the mark).
func cueSpeakerCount(lines []string) int {
	count := 0
	for _, line := range lines {
		if lineIsSpeaker(line) {
			count++
		}
	}
	if count < 2 && len(lines) == 2 && lineIsSpeaker(lines[1]) {
		count = 2
	}
	return count
}

// cueRole is the role facts of one cue: its source line structure, which lines
// are speaker lines, its kind, whether the whole cue is bracket-wrapped, and
// the lyric-vs-spoken role of each line.
type cueRole struct {
	Lines       []string
	SpeakerLine []bool
	Multi       bool
	Kind        string
	Wrapped     bool
	Lyric       []bool
}

// cueRoleOf derives the role facts: Ordinary, Dialogue, Lyric or mixed
// lyric/dialogue. A cue carrying a music symbol is lyric unless it is mixed
// lyric and dialogue; a mixed cue needs multi-speaker evidence and both sung
// and spoken lines.
func cueRoleOf(cue Cue) cueRole {
	lines := cueLines(cue.Plain)
	role := cueRole{
		Lines:       lines,
		SpeakerLine: make([]bool, len(lines)),
		Lyric:       make([]bool, len(lines)),
		Wrapped:     textBracketWrapped(strings.TrimSpace(cue.Plain)),
	}
	hasMusic := false
	for i, line := range lines {
		if lineIsSpeaker(line) {
			role.SpeakerLine[i] = true
		}
		if hasMusicSymbol(line) {
			hasMusic = true
			role.Lyric[i] = true
		}
	}
	role.Multi = cueSpeakerCount(lines) >= 2 || cue.MultiSpeaker
	hasSung, hasSpoken := false, false
	for _, lyric := range role.Lyric {
		if lyric {
			hasSung = true
		} else {
			hasSpoken = true
		}
	}
	switch {
	case role.Multi && hasSung && hasSpoken:
		role.Kind = RoleMixedLyric
	case hasMusic:
		role.Kind = RoleLyric
		for i := range role.Lyric {
			role.Lyric[i] = true
		}
	default:
		if role.Multi {
			role.Kind = RoleDialogue
		} else {
			role.Kind = RoleOrdinary
		}
	}
	return role
}

// LyricLines and SpokenLines join the lines of each role in source order.
func (r cueRole) LyricLines() string {
	var lines []string
	for i, line := range r.Lines {
		if r.Lyric[i] {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func (r cueRole) SpokenLines() string {
	var lines []string
	for i, line := range r.Lines {
		if !r.Lyric[i] {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// cueLines splits source text into meaningful trimmed lines, ignoring
// whitespace and empty lines.
func cueLines(plain string) []string {
	var lines []string
	for _, line := range strings.Split(plain, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

// textBracketWrapped reports whether the whole trimmed text is one bracketed
// unit: matched full-width or half-width parentheses, or square brackets.
func textBracketWrapped(text string) bool {
	pairs := map[rune]rune{'（': '）', '(': ')', '[': ']', '【': '】'}
	runes := []rune(text)
	if len(runes) < 2 {
		return false
	}
	closeRune, ok := pairs[runes[0]]
	if !ok || runes[len(runes)-1] != closeRune {
		return false
	}
	depth := 0
	for i, r := range runes {
		switch r {
		case '（', '(', '[', '【':
			depth++
		case '）', ')', ']', '】':
			depth--
			if depth < 0 {
				return false
			}
			if depth == 0 && i != len(runes)-1 {
				return false
			}
		}
	}
	return depth == 0
}

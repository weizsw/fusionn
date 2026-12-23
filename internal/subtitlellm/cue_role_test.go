package subtitlellm

import (
	"reflect"
	"testing"
)

func TestSpeakerMarkLineRule(t *testing.T) {
	cases := []struct {
		line   string
		mark   bool
		rest   string
		reason string
	}{
		{"- xxx", true, "xxx", "dash, one space, text"},
		{"-xxx", true, "xxx", "dash directly attached to text"},
		{"－xxx", true, "xxx", "full-width dash attached to text"},
		{"– xxx", true, "xxx", "en dash, space"},
		{"— xxx", true, "xxx", "em dash, space"},
		{"- 5 minutes", true, "5 minutes", "dash, space, digit is a mark"},
		{"　- xxx", true, "xxx", "leading U+3000 whitespace"},
		{"  - xxx", true, "xxx", "leading ASCII whitespace"},
		{"\u00a0- Hi", true, "Hi", "leading NBSP is Unicode whitespace"},
		{"\u2003- Hi", true, "Hi", "leading em space is Unicode whitespace"},
		{"-5", false, "-5", "digit directly attached"},
		{"-50 is the change", false, "-50 is the change", "negative number"},
		{"—5", false, "—5", "em dash digit"},
		{"--", false, "--", "dash pair"},
		{"-- dash pair", false, "-- dash pair", "dash pair with text"},
		{"——好", false, "——好", "double em dash"},
		{"", false, "", "empty"},
		{"plain", false, "plain", "ordinary text"},
	}
	for _, tc := range cases {
		rest, mark := speakerMarkText(tc.line)
		if mark != tc.mark || rest != tc.rest {
			t.Errorf("speakerMarkText(%q) = (%q, %v), want (%q, %v): %s", tc.line, rest, mark, tc.rest, tc.mark, tc.reason)
		}
		if got := lineIsSpeaker(tc.line); got != tc.mark {
			t.Errorf("lineIsSpeaker(%q) = %v, want %v: %s", tc.line, got, tc.mark, tc.reason)
		}
	}
}

func TestIsTimingDialogueBracketWrapped(t *testing.T) {
	cases := []struct {
		plain string
		want  bool
	}{
		{"(London) (1944)", false},
		{"(hello)\n(world)", false},
		{"（伦敦）", false},
		{"[♪ upbeat music ♪]", false},
		{"How are you?", true},
		{"(Laughs) Fine.", true},
	}
	for _, tc := range cases {
		if got := isTimingDialogue(Cue{Plain: tc.plain}); got != tc.want {
			t.Errorf("isTimingDialogue(%q) = %v, want %v", tc.plain, got, tc.want)
		}
	}
}

func TestCueSpeakerCount(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  int
	}{
		{"ordinary two lines", []string{"hello", "world"}, 0},
		{"two marked lines", []string{"- yes", "- no"}, 2},
		{"two lines only second marked", []string{"Are we there?", "- Soon."}, 2},
		{"three lines only last marked", []string{"first", "second", "- third"}, 1},
		{"three marked lines", []string{"- one", "- two", "- three"}, 3},
		{"numeric minus lines", []string{"-5", "-50"}, 0},
		{"numeric minus then marked second line", []string{"-5", "- 5"}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cueSpeakerCount(tc.lines); got != tc.want {
				t.Fatalf("cueSpeakerCount(%q) = %d, want %d", tc.lines, got, tc.want)
			}
		})
	}
}

func TestCueRole(t *testing.T) {
	cases := []struct {
		name    string
		plain   string
		multi   bool
		kind    string
		wrapped bool
		lyric   []bool
	}{
		{
			name:  "ordinary single line",
			plain: "How are you?",
			kind:  RoleOrdinary,
		},
		{
			name:  "ordinary two lines",
			plain: "How are you?\nFine thanks.",
			kind:  RoleOrdinary,
		},
		{
			name:  "dialogue two marked lines",
			plain: "- Yes?\n- No.",
			kind:  RoleDialogue,
			multi: true,
		},
		{
			name:  "dialogue two lines only second marked",
			plain: "Are we there?\n- Soon.",
			kind:  RoleDialogue,
			multi: true,
		},
		{
			name:  "three lines only last marked is not dialogue",
			plain: "first\nsecond\n- third",
			kind:  RoleOrdinary,
		},
		{
			name:  "dash digit shapes",
			plain: "- 5 minutes\n-5\n——好",
			kind:  RoleOrdinary,
		},
		{
			name:  "lyric single line",
			plain: "♪ Hold me closer ♪",
			kind:  RoleLyric,
			lyric: []bool{true},
		},
		{
			name:  "lyric with unmarked continuation line",
			plain: "♪ Silent night, holy night\nAll is calm, all is bright",
			kind:  RoleLyric,
			lyric: []bool{true, true},
		},
		{
			name:  "mixed lyric and dialogue",
			plain: "- ♪ Sail away ♪\n- Stay here.",
			kind:  RoleMixedLyric,
			multi: true,
			lyric: []bool{true, false},
		},
		{
			name:  "mixed lyric with unmarked continuation",
			plain: "♪ Sail into distant shining stars ♪\n- First preparations and final preparations.",
			kind:  RoleMixedLyric,
			multi: true,
			lyric: []bool{true, false},
		},
		{
			name:    "bracketed music description is lyric and wrapped",
			plain:   "[♪ upbeat music ♪]",
			kind:    RoleLyric,
			wrapped: true,
			lyric:   []bool{true},
		},
		{
			name:    "bracketed caption is ordinary and wrapped",
			plain:   "（伦敦）",
			kind:    RoleOrdinary,
			wrapped: true,
		},
		{
			name:  "two speakers on one line is dialogue",
			plain: "- yes - no",
			kind:  RoleDialogue,
			multi: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cue := Cue{ID: 1, Start: 1000, End: 3000, Plain: tc.plain, Display: tc.plain, Alignment: 2, MultiSpeaker: tc.multi}
			role := cueRoleOf(cue)
			if role.Kind != tc.kind {
				t.Errorf("Kind = %q, want %q", role.Kind, tc.kind)
			}
			if role.Multi != tc.multi {
				t.Errorf("Multi = %v, want %v", role.Multi, tc.multi)
			}
			if role.Wrapped != tc.wrapped {
				t.Errorf("Wrapped = %v, want %v", role.Wrapped, tc.wrapped)
			}
			wantLyric := tc.lyric
			if wantLyric == nil {
				wantLyric = make([]bool, len(role.Lines))
			}
			if !reflect.DeepEqual(role.Lyric, wantLyric) {
				t.Errorf("Lyric = %v, want %v", role.Lyric, wantLyric)
			}
		})
	}
}

// A parsed cue's MultiSpeaker field follows the one line rule: two marked
// lines or a two-line cue whose second line is marked are dialogue; a
// three-line cue with only the last line marked is not.
func TestBuildCueMultiSpeakerUsesLineRule(t *testing.T) {
	cases := []struct {
		text  string
		multi bool
	}{
		{"- yes\n- no", true},
		{"Are we there?\n- Soon.", true},
		{"first\nsecond\n- third", false},
		{"- 5 minutes\n- 10 minutes", true},
		{"-5\n-50", false},
		{"--\n——好", false},
		{"－xxx\n-yyy", true},
	}
	for _, tc := range cases {
		cue := buildCue(1, rawCue{start: 1000, end: 3000, text: tc.text}, styleInfo{alignment: 2}, 1920, 1080)
		if cue.MultiSpeaker != tc.multi {
			t.Errorf("buildCue(%q).MultiSpeaker = %v, want %v (plain=%q)", tc.text, cue.MultiSpeaker, tc.multi, cue.Plain)
		}
	}
}

// extractGroupLines takes per-line lyric marking from the cue role: in a
// lyric cue every line is lyric, including an unmarked continuation line.
func TestExtractGroupLinesLyricFromRole(t *testing.T) {
	cues := []Cue{
		{ID: 1, Plain: "♪ Silent night, holy night\nAll is calm, all is bright"},
		{ID: 2, Plain: "- ♪ Sail away ♪\n- Stay here."},
		{ID: 3, Plain: "Ordinary line"},
	}
	views, infos := extractGroupLines(cues, "e")
	wantSongs := []bool{true, true, true, false, false}
	if len(views) != len(wantSongs) {
		t.Fatalf("got %d views, want %d: %+v", len(views), len(wantSongs), views)
	}
	for i, want := range wantSongs {
		if views[i].IsSong != want || infos[i].IsLyric != want {
			t.Errorf("line %d (%q): IsSong=%v IsLyric=%v, want %v", i, views[i].Text, views[i].IsSong, infos[i].IsLyric, want)
		}
	}
}

package subtitlellm

import (
	"context"
	"strings"
	"testing"

	"github.com/fusionn/internal/config"
)

func sdhCueFixture(t *testing.T) (Bundle, config.LLMConfig, *cannedPort) {
	t.Helper()
	bundle := makeBundle(
		[]Cue{
			{ID: 1, Start: 1000, End: 3000, Display: "Hello"},
			{ID: 2, Start: 4000, End: 6000, Display: "[door slams]"},
			{ID: 3, Start: 7000, End: 9000, Display: "(sighs)"},
			{ID: 4, Start: 10000, End: 12000, Display: "[♪ upbeat music ♪]"},
			{ID: 5, Start: 13000, End: 15000, Display: "(Laughs) Fine."},
			{ID: 6, Start: 16000, End: 18000, Display: "[door slams]"},
		},
		[]Cue{
			{ID: 1, Start: 1000, End: 4500, Display: "你好"},
			{ID: 2, Start: 16000, End: 18000, Display: "关门声"},
		},
	)
	port := newCannedPort(map[string]string{
		"subtitle_mapping": `{"alignments":[{"en_ids":[1],"zh_ids":[1],"layer":"bottom","kind":"dialogue"},{"en_ids":[2],"zh_ids":[],"layer":"bottom","kind":"unknown"},{"en_ids":[3],"zh_ids":[],"layer":"bottom","kind":"unknown"},{"en_ids":[4],"zh_ids":[],"layer":"top","kind":"unknown"},{"en_ids":[5],"zh_ids":[],"layer":"bottom","kind":"unknown"},{"en_ids":[6],"zh_ids":[2],"layer":"bottom","kind":"dialogue"}]}`,
	})
	cfg := episodeConfig(t)
	cfg.StripSDHCues = true
	return bundle, cfg, port
}

func planSDHEpisode(t *testing.T, bundle Bundle, cfg config.LLMConfig, port *cannedPort, sourceSDH bool) (string, Audit) {
	t.Helper()
	rendered, audit, err := PlanEpisode(context.Background(), EpisodeRequest{
		Bundle: bundle, Config: cfg, Style: renderTestStyle(), Width: 1920, Height: 1080,
		Engine: &Engine{port: port}, SourceSDH: sourceSDH,
	})
	if err != nil {
		t.Fatalf("PlanEpisode: %v", err)
	}
	return string(rendered), audit
}

func TestPlanEpisodeHidesOneSidedSDHSoundCues(t *testing.T) {
	bundle, cfg, port := sdhCueFixture(t)
	out, audit := planSDHEpisode(t, bundle, cfg, port, true)

	events := parseDialogues(t, out)
	for _, d := range events {
		switch d.start {
		case 1000:
			// Its Chinese time overlaps the hidden cue 2; the pair is unchanged.
			if d.end != 3000 || !strings.Contains(d.text, "你好") || !strings.Contains(d.text, "Hello") {
				t.Fatalf("overlapping pair changed: %+v", d)
			}
		case 4000:
			t.Fatalf("cue 2 [door slams] rendered: %s", out)
		case 7000:
			t.Fatalf("cue 3 (sighs) rendered: %s", out)
		case 10000:
			if !strings.Contains(d.text, "[♪ upbeat music ♪]") {
				t.Fatalf("lyric text changed: %q", d.text)
			}
		case 13000:
			if !strings.Contains(d.text, "(Laughs) Fine.") {
				t.Fatalf("inline bracket text changed: %q", d.text)
			}
		case 16000:
			if !strings.Contains(d.text, "关门声") || !strings.Contains(d.text, "[door slams]") {
				t.Fatalf("paired bilingual cue changed: %q", d.text)
			}
		}
	}
	seen := map[int]bool{}
	for _, d := range events {
		seen[d.start] = true
	}
	for _, want := range []int{1000, 10000, 13000, 16000} {
		if !seen[want] {
			t.Fatalf("kept cue at %d missing from output:\n%s", want, out)
		}
	}
	if audit.HiddenSDHCues == nil || audit.HiddenSDHCues.Count != 2 || len(audit.HiddenSDHCues.IDs) != 2 ||
		audit.HiddenSDHCues.IDs[0] != 2 || audit.HiddenSDHCues.IDs[1] != 3 {
		t.Fatalf("HiddenSDHCues = %+v, want IDs [2 3]", audit.HiddenSDHCues)
	}
}

func TestPlanEpisodeKeepsSDHSoundCuesWhenStripDisabled(t *testing.T) {
	bundle, cfg, port := sdhCueFixture(t)
	cfg.StripSDHCues = false
	out, audit := planSDHEpisode(t, bundle, cfg, port, true)
	if !strings.Contains(out, "[door slams]") || !strings.Contains(out, "(sighs)") {
		t.Fatalf("strip disabled still hid sound cues:\n%s", out)
	}
	if audit.HiddenSDHCues != nil {
		t.Fatalf("HiddenSDHCues = %+v, want nil when strip disabled", audit.HiddenSDHCues)
	}
}

func TestPlanEpisodeKeepsSDHSoundCuesOnNonSDHTrack(t *testing.T) {
	bundle, cfg, port := sdhCueFixture(t)
	out, audit := planSDHEpisode(t, bundle, cfg, port, false)
	if !strings.Contains(out, "[door slams]") || !strings.Contains(out, "(sighs)") {
		t.Fatalf("non-SDH track hid sound cues:\n%s", out)
	}
	if audit.HiddenSDHCues != nil {
		t.Fatalf("HiddenSDHCues = %+v, want nil on non-SDH track", audit.HiddenSDHCues)
	}
}

func TestPlanEpisodeSDHStripReusesCachedAlignment(t *testing.T) {
	bundle, cfg, port := sdhCueFixture(t)
	cfg.StripSDHCues = false
	first, _ := planSDHEpisode(t, bundle, cfg, port, false)
	calls := port.totalCalls()
	for _, tc := range []struct{ strip, sdh bool }{{false, true}, {true, false}, {true, true}} {
		cfg.StripSDHCues = tc.strip
		out, audit := planSDHEpisode(t, bundle, cfg, port, tc.sdh)
		if port.totalCalls() != calls {
			t.Fatalf("%+v issued %d model calls, want 0 (cache reuse)", tc, port.totalCalls()-calls)
		}
		if hidden := tc.strip && tc.sdh; hidden == (out == first) || hidden != (audit.HiddenSDHCues != nil) {
			t.Fatalf("%+v: audit %+v, output:\n%s", tc, audit.HiddenSDHCues, out)
		}
	}
}

// A cue is a sound cue only when nothing but speaker marks sits outside its
// brackets, and text the model placed on screen is never one.
func TestPlanEpisodeTellsSoundCuesFromSpeechAndOnScreenText(t *testing.T) {
	for _, tc := range []struct {
		plain  string
		kind   string
		hidden bool
	}{
		{"(sighs)\n(door slams)", KindUnknown, true},
		{"[door slams (loudly)]", KindUnknown, true},
		{"[door\nslams]", KindUnknown, true},
		{"[door slams]", KindDialogue, true},
		{"- [sighs]", KindUnknown, true},
		{"- [sighs]\n- [groans]", KindUnknown, true},
		{"[sighs]\n- [groans]", KindUnknown, true},
		{"- [sighs]\n- I know.", KindUnknown, false},
		{"- [♪ upbeat music ♪]\n- [groans]", KindUnknown, false},
		{"(Laughs) Fine. (sighs)", KindUnknown, false},
		{"[sighs]\nI know.\n[door slams]", KindUnknown, false},
		{"(sighs]", KindUnknown, false},
		{"[London, 1944]", KindOnScreenText, false},
	} {
		t.Run(tc.kind+"/"+tc.plain, func(t *testing.T) {
			display := joinCueLines(tc.plain)
			bundle := makeBundle(
				[]Cue{
					{ID: 1, Start: 1000, End: 3000, Display: "Hello"},
					{ID: 2, Start: 4000, End: 6000, Plain: tc.plain, Display: display},
				},
				[]Cue{{ID: 1, Start: 1000, End: 3000, Display: "你好"}},
			)
			port := newCannedPort(map[string]string{
				"subtitle_mapping": `{"alignments":[{"en_ids":[1],"zh_ids":[1],"layer":"bottom","kind":"dialogue"},{"en_ids":[2],"zh_ids":[],"layer":"bottom","kind":"` + tc.kind + `"}]}`,
			})
			cfg := episodeConfig(t)
			cfg.StripSDHCues = true
			out, audit := planSDHEpisode(t, bundle, cfg, port, true)
			rendered := false
			for _, d := range parseDialogues(t, out) {
				rendered = rendered || d.start == 4000
			}
			if rendered == tc.hidden || (audit.HiddenSDHCues != nil) != tc.hidden {
				t.Fatalf("hidden audit = %+v, want hidden %v:\n%s", audit.HiddenSDHCues, tc.hidden, out)
			}
		})
	}
}

// The audit file exists only with the cache on, so the log must name the hidden
// cues too.
func TestPlanEpisodeLogsHiddenSDHCues(t *testing.T) {
	bundle, cfg, port := sdhCueFixture(t)
	cfg.CacheEnabled = false
	buf := capturePanicLogs(t)
	planSDHEpisode(t, bundle, cfg, port, false)
	if strings.Contains(buf.String(), "event=sdh_cues_hidden") {
		t.Fatalf("logged hidden cues when none were hidden:\n%s", buf.String())
	}
	planSDHEpisode(t, bundle, cfg, port, true)
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "event=sdh_cues_hidden") {
			if !strings.Contains(line, " INFO ") || !strings.Contains(line, "count=2") || !strings.Contains(line, `cue_ids="[2 3]"`) {
				t.Fatalf("hidden cue line = %s", line)
			}
			return
		}
	}
	t.Fatalf("no sdh_cues_hidden line:\n%s", buf.String())
}

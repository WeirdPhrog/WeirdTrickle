package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"

	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"

	"go.yaml.in/yaml/v2"
)

func written(t testing.TB, cfg Config) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := cfg.WriteYAML(&out); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// sampleConfig has every kind of scalar and of list.
func sampleConfig() Config {
	groups := []*models.Group{
		{ID: intID.ID{1}, Name: "Первая", Interface: "nwg0", Color: "#ffffff", Enable: true},
		{ID: intID.ID{2}, Name: "empty", Rules: []*models.Rule{}},
		{ID: intID.ID{3}, Interface: "direct"},
	}
	subs := []*models.Subscription{
		{ID: intID.ID{4}, Name: "list", Interface: "nwg0", URL: "https://example.test/a", Interval: 86400, LastUpdate: 5, Enable: true},
		{ID: intID.ID{5}, Rules: []*models.SubscriptionRule{}},
		{ID: intID.ID{6}, URL: "https://example.test/b"},
	}
	for i, value := range []string{"example.com", "", " ", "true", "null", "009", "сайт.рф", "😎\n# : \"\\", "\x00\a\b\t\r\v\f\x1b\x7f\u0085\u00a0\u2028\ufeff\ufffe\ufffd", "10.0.0.0/8", "\xff\x00 cp1251: \xef\xf0", "\xc0\x80"} {
		id := intID.ID{0xab, 0, 0, byte(i)}
		kind := []string{"domain", "namespace", "wildcard", "subnet", "subnet6", "regex"}[i%6]
		g, s := groups[i%2*2], subs[i%2*2]
		g.Rules = append(g.Rules, &models.Rule{ID: id, Name: value, Type: kind, Rule: value, Enable: i%3 == 0})
		s.Rules = append(s.Rules, &models.SubscriptionRule{ID: id, Type: kind, Rule: value, Enable: i%3 != 0})
	}
	link := []string{"br0"}
	return Config{ConfigVersion: constant.ConfigVersion, App: &App{Link: &link}, Groups: &groups, Subscriptions: &subs}
}

func TestReadYAMLStreamsWrittenLists(t *testing.T) {
	cfg := sampleConfig()
	text := written(t, cfg)
	doc, cut, err := cutRules(bytes.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if len(cut.lists) != 4 || strings.Count(string(doc), "- id:") != 6+4 {
		t.Fatalf("%d lists were cut, the rest is:\n%s", len(cut.lists), doc)
	}
	if got, want := bytes.Count(doc, []byte("\n")), bytes.Count(text, []byte("\n")); got != want {
		t.Fatalf("line numbers changed: %d lines instead of %d", got, want)
	}
	var read Config
	if err := read.ReadYAML(iotestSeeker{iotest.OneByteReader(bytes.NewReader(text)), bytes.NewReader(text)}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(read, cfg) {
		t.Fatal("data changed after writing and reading")
	}
}

type iotestSeeker struct {
	io.Reader
	io.Seeker
}

// The result and the error must not depend on which reader handled a list.
func TestReadYAMLMatchesParser(t *testing.T) {
	text := written(t, sampleConfig())
	compare := func(what string, text []byte) (streamed bool) {
		t.Helper()
		var want, got Config
		wantErr := yaml.Unmarshal(text, &want)
		gotErr := got.ReadYAML(bytes.NewReader(text))
		// The parser decodes characters some way ahead, so the distance to a
		// broken one decides whether it reports that or an earlier error, or
		// nothing after the end of the document.
		ended := bytes.Contains(text, []byte("\n...\n")) || bytes.Contains(text, []byte("\n---\n"))
		if strings.Contains(fmt.Sprint(wantErr, gotErr), "UTF-8") && (ended || wantErr != nil && gotErr != nil) {
			return false
		}
		if fmt.Sprint(wantErr) != fmt.Sprint(gotErr) {
			t.Fatalf("%s: error %v, want %v\n%s", what, gotErr, wantErr, text)
		}
		if wantErr == nil && !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: unexpected result\n%s", what, text)
		}
		_, cut, err := cutRules(bytes.NewReader(text))
		return err == nil && len(cut.lists) > 0
	}
	compare("written", text)
	compare("no final line break", bytes.TrimSuffix(text, []byte("\n")))
	compare("CRLF", bytes.ReplaceAll(text, []byte("\n"), []byte("\r\n")))
	compare("anchor", []byte("groups:\n- &a\n  id: \"01000000\"\n  rules:\n  - id: \"02000000\"\n    name: \"\"\n    type: \"domain\"\n    rule: \"a.b\"\n    enable: true\n- *a\n"))
	block := "groups:\n- id: \"01000000\"\n  name: |\n   x\nsubscriptions:\n- id: \"01000000\"\n  name: |\n  rules:\n  - id: \"02000000\"\n    type: \"domain\"\n    rule: \"a.b\"\n    enable: true\n"
	compare("block scalar", []byte(block))
	for _, name := range []string{"entware/usr/share", "openwrt/var/lib"} {
		shipped, err := os.ReadFile("../../../files/" + name + "/magitrickle/config.yaml")
		if err != nil {
			t.Fatal(err)
		}
		compare(name, shipped)
	}
	// YAML 1.1 has more line breaks, which also end a comment.
	one := "groups:\n- id: \"01000000\"\n  rules:\n  - id: \"02000000\"\n    name: \"\"\n    type: \"domain\"\n    rule: \"a.b\"\n    enable: true\n"
	for _, lineBreak := range []string{"\r", "\u0085", "\u2028", "\u2029"} {
		for _, hidden := range []string{"    enable: false", "    rule: other.example", "    type: subnet", "  - id: \"03000000\"", "- id: \"03000000\""} {
			for _, comment := range []string{"    # comment", "\n#", "# one\n  # two"} {
				compare("comment", []byte(one+comment+lineBreak+hidden+"\n"))
			}
		}
	}
	compare("another !!binary", append([]byte("%TAG !! tag:example.test,2000:\n---\n"), text...))

	random := rand.New(rand.NewPCG(1, 2))
	lines := bytes.SplitAfter(text, []byte("\n"))
	extra := []string{"\n", "# comment\n", "    # comment\n", "  \n", "\t\n", "---\n", "...\n", "    x: 1\n", "      y\n", "  rules:\n", "  rules: []\n",
		"groups:\n", "subscriptions:\n", "- id: \"07000000\"\n", "  - \n", "  - ~\n", "-\n", "  name: |\n", "  name: >-\n", "    rule: plain.example\n",
		"  - id: \"08000000\"\n", "    type: 'domain'\n", "    enable: yes\n", "    enable: \"true\"\n", "  - &a\n", "  - *a\n", "zz", "  color: \"#000000\"\n",
		"    # comment\r    enable: false\n", "# comment\u2028    rule: other.example\n", "    rule: !!binary /w==\n", "    rule: !!binary YQ==\n"}
	const damage = " -:\"'\\\n#a0\t"
	streamed := 0
	for i := range 3000 {
		changed := make([][]byte, len(lines))
		copy(changed, lines)
		for range 1 + random.IntN(3) {
			at := random.IntN(len(changed) - 2)
			switch random.IntN(5) {
			case 0:
				changed = append(changed[:at:at], changed[at+1:]...)
			case 1:
				changed = append(changed[:at:at], append([][]byte{changed[random.IntN(len(changed))]}, changed[at:]...)...)
			case 2:
				changed[at], changed[at+1] = changed[at+1], changed[at]
			case 3:
				changed = append(changed[:at:at], append([][]byte{[]byte(extra[random.IntN(len(extra))])}, changed[at:]...)...)
			case 4:
				line := bytes.Clone(changed[at])
				if len(line) == 0 {
					break
				}
				if n := random.IntN(len(line)); random.IntN(2) == 0 {
					line = append(line[:n], line[n+1:]...)
				} else {
					line[n] = damage[random.IntN(len(damage))]
				}
				changed[at] = line
			}
		}
		if compare(fmt.Sprintf("variant %d", i), bytes.Join(changed, nil)) {
			streamed++
		}
	}
	if streamed < 2000 {
		t.Fatalf("only %d variants had a list to stream", streamed)
	}
}

func TestReadYAMLReportsReadErrors(t *testing.T) {
	fail := errors.New("input/output error")
	text := written(t, largeConfig(2000))
	src := iotestSeeker{io.MultiReader(bytes.NewReader(text[:len(text)/2]), iotest.ErrReader(fail)), nil}
	if err := new(Config).ReadYAML(src); !errors.Is(err, fail) {
		t.Fatalf("a part of the file was accepted: %v", err)
	}
	src = iotestSeeker{iotest.TimeoutReader(bytes.NewReader(text)), nil}
	if err := new(Config).ReadYAML(src); !errors.Is(err, iotest.ErrTimeout) {
		t.Fatalf("a read error in the middle was ignored: %v", err)
	}
}

// A list that was saved must also load, so reading may not take many times the
// memory of the result.
func TestReadYAMLMemory(t *testing.T) {
	const rules = 50000
	subs, group := largeConfig(rules), &models.Group{}
	for _, s := range *subs.Subscriptions {
		for _, r := range s.Rules {
			group.Rules = append(group.Rules, &models.Rule{ID: r.ID, Name: "name", Type: r.Type, Rule: r.Rule, Enable: r.Enable})
		}
	}
	group.Rules[rules/2].Name = "\xff" // is written as !!binary
	for name, cfg := range map[string]Config{"subscriptions": subs, "group": {Groups: &[]*models.Group{group}}} {
		text := written(t, cfg)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if err := new(Config).ReadYAML(bytes.NewReader(text)); err != nil {
			t.Fatal(err)
		}
		runtime.ReadMemStats(&after)
		if used := (after.TotalAlloc - before.TotalAlloc) / rules; used > 300 {
			t.Errorf("%s: %d bytes allocated for each rule", name, used)
		} else {
			t.Logf("%s: %d bytes allocated for each rule", name, used)
		}
	}
}

func BenchmarkLoadLargeConfig(b *testing.B) {
	text := written(b, largeConfig(50000))
	for name, read := range map[string]func(*Config) error{
		"streamed": func(c *Config) error { return c.ReadYAML(bytes.NewReader(text)) },
		"yaml":     func(c *Config) error { return yaml.Unmarshal(text, c) },
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := read(new(Config)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

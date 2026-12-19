package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"

	"go.yaml.in/yaml/v2"
)

func TestWriteYAML(t *testing.T) {
	groups := []*models.Group{
		{ID: intID.ID{1}, Name: "Группа: #1", Interface: "direct", Color: "#abcdef", Enable: true},
		{ID: intID.ID{2}, Rules: []*models.Rule{}},
	}
	subs := []*models.Subscription{
		{ID: intID.ID{3}, Name: "да", Interface: "opkgtun11", URL: "https://example.test/a?x=y&z=#5", Interval: 86400, LastUpdate: ^uint32(0), Enable: true},
		{ID: intID.ID{4}, Rules: []*models.SubscriptionRule{}},
	}
	for i, value := range []string{"", "true", "null", "~", "009", "😎\n# : \"\\", "\x00\a\b\t\r\v\f\x1b\x7f\u0085\u2028\u2029\ufeff\ufffe\uffff", "\xff", strings.Repeat("x", 70000)} {
		id := intID.ID{0, 0, 0, byte(i + 1)}
		groups[0].Rules = append(groups[0].Rules, &models.Rule{ID: id, Name: value, Rule: "*.example.test", Type: "wildcard", Enable: i%2 == 0})
		subs[0].Rules = append(subs[0].Rules, &models.SubscriptionRule{ID: id, Rule: value, Type: "domain", Enable: i%2 != 0})
	}
	app := &App{HTTPWeb: &HTTPWeb{AllowedHosts: &[]string{"router.test"}}, SubscriptionFetchInterface: new("opkgtun10")}
	for _, cfg := range []Config{
		{ConfigVersion: constant.ConfigVersion, App: app, Groups: &groups, Subscriptions: &subs},
		{ConfigVersion: constant.ConfigVersion, Groups: &[]*models.Group{}, Subscriptions: &[]*models.Subscription{}},
	} {
		var out bytes.Buffer
		if err := cfg.WriteYAML(&out); err != nil {
			t.Fatal(err)
		}
		var read Config
		if err := yaml.UnmarshalStrict(out.Bytes(), &read); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(cfg, read) {
			t.Fatal("data changed after streaming YAML and reloading")
		}
	}
}

func TestWriteYAMLRejectsMissingItems(t *testing.T) {
	for _, cfg := range []Config{
		{Groups: &[]*models.Group{nil}},
		{Subscriptions: &[]*models.Subscription{nil}},
		{Groups: &[]*models.Group{{Rules: []*models.Rule{nil}}}},
		{Subscriptions: &[]*models.Subscription{{Rules: []*models.SubscriptionRule{nil}}}},
	} {
		if err := cfg.WriteYAML(io.Discard); err == nil {
			t.Fatal("accepted a null item")
		}
	}
}

func TestStreamedFieldsMatchSchema(t *testing.T) {
	// Any new persisted fields must be included in the streamed sections.
	for value, want := range map[reflect.Type]string{
		reflect.TypeFor[Config]():                  "configVersion app groups subscriptions",
		reflect.TypeFor[models.Group]():            "id name color interface enable rules",
		reflect.TypeFor[models.Rule]():             "id name type rule enable",
		reflect.TypeFor[models.Subscription]():     "id name interface enable url interval last_update rules",
		reflect.TypeFor[models.SubscriptionRule](): "id rule type enable",
	} {
		var keys []string
		for i := range value.NumField() {
			f := value.Field(i)
			if key := f.Tag.Get("yaml"); f.IsExported() && key != "-" {
				keys = append(keys, key)
			}
		}
		if strings.Join(keys, " ") != want {
			t.Errorf("%s changed, check WriteYAML: %v", value, keys)
		}
	}
}

func largeConfig(n int) Config {
	subs := make([]*models.Subscription, 20)
	for i := range subs {
		subs[i] = &models.Subscription{ID: intID.ID{byte(i + 1)}, URL: fmt.Sprintf("https://example.test/%d", i), Interface: "opkgtun11", Enable: true}
	}
	for i := range n {
		s := subs[i%len(subs)]
		s.Rules = append(s.Rules, &models.SubscriptionRule{
			ID: intID.ID{1, byte(i >> 16), byte(i >> 8), byte(i)}, Type: "subnet",
			Rule: fmt.Sprintf("10.%d.%d.0/24", i>>8, i%256), Enable: true,
		})
	}
	return Config{ConfigVersion: constant.ConfigVersion, Groups: &[]*models.Group{}, Subscriptions: &subs}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestStreamingWriteErrors(t *testing.T) {
	fail := errors.New("disk full")
	for _, n := range []int{1, 2000} {
		if err := largeConfig(n).WriteYAML(failingWriter{fail}); !errors.Is(err, fail) {
			t.Fatalf("%d rules: expected write error, got %v", n, err)
		}
	}
}

func TestLargeConfigWritesInChunks(t *testing.T) {
	w := &chunkCounter{}
	if err := largeConfig(10000).WriteYAML(w); err != nil {
		t.Fatal(err)
	}
	if w.writes < 2 || w.maxSize > 64*1024 {
		t.Fatalf("expected buffered writes, got %d writes up to %d bytes", w.writes, w.maxSize)
	}
}

type chunkCounter struct {
	writes, maxSize int
}

func (w *chunkCounter) Write(p []byte) (int, error) {
	w.writes++
	w.maxSize = max(w.maxSize, len(p))
	return len(p), nil
}

func BenchmarkSaveLargeConfig(b *testing.B) {
	cfg := largeConfig(50000)
	b.ReportAllocs()
	for b.Loop() {
		if err := cfg.WriteYAML(io.Discard); err != nil {
			b.Fatal(err)
		}
	}
}

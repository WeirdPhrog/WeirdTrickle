package config

import (
	"bufio"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"unicode/utf8"

	"magitrickle/utils/intID"

	"go.yaml.in/yaml/v2"
)

// yaml/v2 retains the event queue for a whole document, even with NewEncoder.
// Let it handle the small settings section and stream the large lists directly.
func (c Config) WriteYAML(dst io.Writer) error {
	header, err := yaml.Marshal(struct {
		Version string `yaml:"configVersion"`
		App     *App   `yaml:"app"`
	}{c.ConfigVersion, c.App})
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(dst, 64*1024)
	w.Write(header)
	if c.Groups != nil {
		writeList(w, "groups", len(*c.Groups))
		for _, g := range *c.Groups {
			if g == nil {
				return fmt.Errorf("cannot save a null group")
			}
			fmt.Fprintf(w, "- id: %q\n  name: %s\n  color: %s\n  interface: %s\n  enable: %t\n",
				g.ID.String(), scalar(g.Name), scalar(g.Color), scalar(g.Interface), g.Enable)
			writeList(w, "  rules", len(g.Rules))
			for _, r := range g.Rules {
				if r == nil {
					return fmt.Errorf("cannot save a null group rule")
				}
				if err := writeRule(w, r.ID, &r.Name, r.Type, r.Rule, r.Enable); err != nil {
					return err
				}
			}
		}
	}
	if c.Subscriptions != nil {
		writeList(w, "subscriptions", len(*c.Subscriptions))
		for _, s := range *c.Subscriptions {
			if s == nil {
				return fmt.Errorf("cannot save a null subscription")
			}
			fmt.Fprintf(w, "- id: %q\n  name: %s\n  interface: %s\n  enable: %t\n  url: %s\n  interval: %d\n  last_update: %d\n",
				s.ID.String(), scalar(s.Name), scalar(s.Interface), s.Enable, scalar(s.URL), s.Interval, s.LastUpdate)
			writeList(w, "  rules", len(s.Rules))
			for _, r := range s.Rules {
				if r == nil {
					return fmt.Errorf("cannot save a null subscription rule")
				}
				if err := writeRule(w, r.ID, nil, r.Type, r.Rule, r.Enable); err != nil {
					return err
				}
			}
		}
	}
	// bufio.Writer retains the first write error, including a partial write.
	return w.Flush()
}

func writeList(w *bufio.Writer, key string, count int) {
	w.WriteString(key)
	if count == 0 {
		w.WriteString(": []\n")
	} else {
		w.WriteString(":\n")
	}
}

func scalar(s string) string {
	return string(appendScalar(nil, s))
}

func appendScalar(b []byte, s string) []byte {
	if !utf8.ValidString(s) {
		b = append(b, "!!binary "...)
		return base64.StdEncoding.AppendEncode(b, []byte(s))
	}
	return strconv.AppendQuote(b, s)
}

// Build each row in the output buffer without allocating per field.
func writeRule(w *bufio.Writer, id intID.ID, name *string, kind, pattern string, enable bool) error {
	b := append(w.AvailableBuffer(), "  - id: \""...)
	b = hex.AppendEncode(b, id[:])
	b = append(b, '"')
	if name != nil {
		b = appendScalar(append(b, "\n    name: "...), *name)
	}
	b = appendScalar(append(b, "\n    type: "...), kind)
	b = appendScalar(append(b, "\n    rule: "...), pattern)
	b = strconv.AppendBool(append(b, "\n    enable: "...), enable)
	_, err := w.Write(append(b, '\n'))
	return err
}

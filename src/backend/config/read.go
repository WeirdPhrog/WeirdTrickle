package config

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"

	"magitrickle/models"
	"magitrickle/utils/intID"

	"go.yaml.in/yaml/v2"
)

// ReadYAML is the counterpart of WriteYAML. yaml/v2 needs about 15 times the
// memory of its result, so a router could save a long list but not load it
// again. Rule lists in the exact format of WriteYAML are therefore read line by
// line. Everything else, including lists edited by hand, is left to yaml/v2.
func (c *Config) ReadYAML(src io.ReadSeeker) error {
	doc, lists, err := cutRules(src)
	if err != nil {
		return err
	}
	var cfg Config
	err = yaml.Unmarshal(doc, &cfg)
	if err == nil && !lists.restore(&cfg) {
		// The text of a list was not a list, for example because it is a part
		// of a multi-line string.
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if doc, err = io.ReadAll(src); err != nil {
			return err
		}
		return yaml.Unmarshal(doc, c)
	}
	*c = cfg
	return err
}

type ruleList struct {
	group        []*models.Rule
	subscription []*models.SubscriptionRule
}

// cutLists holds the lists taken out of a document. In their place it has a
// list with a single rule: the ID is the index here, and the type is mark.
type cutLists struct {
	mark  string
	lists []ruleList
}

// restore reports whether it could put every list back, each exactly once.
func (c *cutLists) restore(cfg *Config) bool {
	missing := make(map[intID.ID]ruleList, len(c.lists))
	for i, list := range c.lists {
		missing[listID(i)] = list
	}
	ok := true
	take := func(id intID.ID) ruleList {
		list, exists := missing[id]
		ok = ok && exists
		delete(missing, id)
		return list
	}
	if cfg.Groups != nil {
		for _, g := range *cfg.Groups {
			if g != nil && len(g.Rules) == 1 && g.Rules[0] != nil && g.Rules[0].Type == c.mark {
				g.Rules = take(g.Rules[0].ID).group
				ok = ok && g.Rules != nil
			}
		}
	}
	if cfg.Subscriptions != nil {
		for _, s := range *cfg.Subscriptions {
			if s != nil && len(s.Rules) == 1 && s.Rules[0] != nil && s.Rules[0].Type == c.mark {
				s.Rules = take(s.Rules[0].ID).subscription
				ok = ok && s.Rules != nil
			}
		}
	}
	return ok && len(missing) == 0
}

func listID(index int) (id intID.ID) {
	binary.BigEndian.PutUint32(id[:], uint32(index))
	return id
}

// cutRules returns the document without the lists it could read itself.
func cutRules(src io.Reader) ([]byte, *cutLists, error) {
	var doc bytes.Buffer
	cut := &cutLists{mark: rand.Text()}
	r := &lineReader{src: bufio.NewReaderSize(src, 64*1024)}
	groups, subscriptions := false, false
	for r.next(); len(r.line) > 0; {
		if r.line[0] != ' ' && r.line[0] != '-' && !isBlank(r.line) {
			groups, subscriptions = string(r.line) == "groups:\n", string(r.line) == "subscriptions:\n"
		}
		list := (groups || subscriptions) && string(r.line) == "  rules:\n"
		doc.Write(r.line)
		r.next()
		if list {
			if err := cut.list(&doc, r, groups); err != nil {
				return nil, nil, err
			}
		}
	}
	if !errors.Is(r.err, io.EOF) {
		return nil, nil, r.err
	}
	return doc.Bytes(), cut, nil
}

// list reads the rules that begin at the current line. Where the format is not
// exact it stops and returns everything read so far to the document.
func (c *cutLists) list(doc *bytes.Buffer, r *lineReader, group bool) error {
	itemLines := 4
	if group {
		itemLines = 5
	}
	var list ruleList
	var rest []byte // lines after the last complete rule
	count := 0
	for bytes.HasPrefix(r.line, []byte("  - ")) {
		for i := 0; i < itemLines && len(r.line) > 0 && r.line[0] == ' '; i++ {
			rest = append(rest, r.line...)
			r.next()
		}
		rule, ok := parseRule(rest, group)
		if !ok {
			break
		}
		rest = rest[:0]
		count++
		if group {
			list.group = append(list.group, &models.Rule{ID: rule.ID, Name: rule.Name, Type: rule.Type, Rule: rule.Rule, Enable: rule.Enable})
		} else {
			list.subscription = append(list.subscription, &models.SubscriptionRule{ID: rule.ID, Rule: rule.Rule, Type: rule.Type, Enable: rule.Enable})
		}
	}
	exact := count > 0 && len(rest) == 0
	for exact && isBlank(r.line) {
		rest = append(rest, r.line...)
		r.next()
	}
	if exact && endsList(r.line) {
		// Empty lines keep the line numbers in the errors of yaml/v2. If !!binary
		// has another meaning in this document, the mark does not come back.
		fmt.Fprintf(doc, "  - id: %q\n    type: !!binary %s\n    enable: true\n", listID(len(c.lists)), base64.StdEncoding.EncodeToString([]byte(c.mark)))
		doc.Write(bytes.Repeat([]byte{'\n'}, count*itemLines-3))
		c.lists = append(c.lists, list)
	} else {
		w := bufio.NewWriter(doc)
		for _, rule := range list.group {
			writeRule(w, rule.ID, &rule.Name, rule.Type, rule.Rule, rule.Enable)
		}
		for _, rule := range list.subscription {
			writeRule(w, rule.ID, nil, rule.Type, rule.Rule, rule.Enable)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	doc.Write(rest)
	return nil
}

// In YAML 1.1 other line breaks end a comment too, and a key may follow.
func isBlank(line []byte) bool {
	line = bytes.TrimLeft(line, " ")
	return len(line) > 0 && (line[0] == '\n' || line[0] == '#' && !bytes.ContainsAny(line, "\r\u0085\u2028\u2029"))
}

// endsList reports whether the line cannot belong to the rule before it: it is
// the end of the file, the next item of the section or another key.
func endsList(line []byte) bool {
	if len(line) == 0 || bytes.HasPrefix(line, []byte("- ")) {
		return true
	}
	line = bytes.TrimPrefix(line, []byte("  "))
	return len(line) > 0 && line[0] >= 'a' && line[0] <= 'z'
}

// parseRule accepts only what writeRule writes.
func parseRule(text []byte, group bool) (rule models.Rule, ok bool) {
	ok = true
	field := func(key string) []byte {
		value, found := bytes.CutPrefix(text, []byte(key))
		value, text, _ = bytes.Cut(value, []byte{'\n'})
		ok = ok && found
		return value
	}
	str := func(key string) string {
		s, exact := parseString(field(key))
		ok = ok && exact
		return s
	}
	id := field("  - id: ")
	if len(id) != 10 || id[0] != '"' || id[9] != '"' {
		return rule, false
	}
	if _, err := hex.Decode(rule.ID[:], id[1:9]); err != nil {
		return rule, false
	}
	if group {
		rule.Name = str("    name: ")
	}
	rule.Type = str("    type: ")
	for _, known := range []string{models.RuleTypeDomain, models.RuleTypeNamespace, models.RuleTypeWildcard, models.RuleTypeSubnet, models.RuleTypeSubnet6} {
		if rule.Type == known {
			rule.Type = known // Do not keep a copy for each rule.
		}
	}
	rule.Rule = str("    rule: ")
	enable := string(field("    enable: "))
	rule.Enable = enable == "true"
	return rule, ok && (rule.Enable || enable == "false") && len(text) == 0
}

// parseString accepts only what appendScalar writes.
func parseString(text []byte) (s string, ok bool) {
	if len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"' {
		value := text[1 : len(text)-1]
		if !bytes.ContainsFunc(value, func(r rune) bool { return r < ' ' || r > '~' || r == '"' || r == '\\' }) {
			return string(value), true
		}
	}
	var err error
	if data, binary := bytes.CutPrefix(text, []byte("!!binary ")); binary {
		var value []byte
		value, err = base64.StdEncoding.AppendDecode(nil, data)
		s = string(value)
	} else {
		s, err = strconv.Unquote(string(text))
	}
	return s, err == nil && bytes.Equal(appendScalar(nil, s), text)
}

type lineReader struct {
	src  *bufio.Reader
	line []byte // with its line break, valid until next; empty at the end
	long []byte
	err  error
}

func (r *lineReader) next() {
	if r.err != nil {
		r.line = nil
		return
	}
	r.long = r.long[:0]
	for {
		r.line, r.err = r.src.ReadSlice('\n')
		if len(r.long) == 0 && r.err != bufio.ErrBufferFull {
			return
		}
		r.long = append(r.long, r.line...)
		if r.err != bufio.ErrBufferFull {
			r.line = r.long
			return
		}
	}
}

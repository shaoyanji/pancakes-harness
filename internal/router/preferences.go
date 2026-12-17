package router

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxStyleBytes = 256

// Only explicitly tagged bullets in a configured file can leave the machine.
type Preferences []styleRule

type styleRule struct{ topic, text string }

func (p *Preferences) Load(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	var rules Preferences
	scanner := bufio.NewScanner(file)
	for line := 1; scanner.Scan(); line++ {
		entry, ok := strings.CutPrefix(scanner.Text(), "- [style:")
		if !ok {
			continue
		}
		topic, text, ok := strings.Cut(entry, "] ")
		text = strings.TrimSpace(text)
		if !ok || !utf8.ValidString(entry) || text == "" || len(text) > maxStyleBytes || !validTopic(topic) {
			return fmt.Errorf("%s:%d: expected - [style:word] guidance (1–256 bytes)", path, line)
		}
		rules = append(rules, styleRule{strings.ToLower(topic), text})
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	*p = append(*p, rules...)
	return nil
}

func validTopic(topic string) bool {
	if topic == "*" {
		return true
	}
	return topic != "" && strings.IndexFunc(topic, wordBreak) == -1
}

func wordBreak(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

func (p Preferences) selectStyle(question string) string {
	if len(p) == 0 {
		return ""
	}
	words := map[string]bool{"*": true}
	for _, word := range strings.FieldsFunc(strings.ToLower(question), wordBreak) {
		words[word] = true
	}
	var style strings.Builder
	for _, rule := range p {
		if !words[rule.topic] {
			continue
		}
		if style.Len() > 0 {
			if style.Len()+1+len(rule.text) > maxStyleBytes {
				continue
			}
			style.WriteByte('\n')
		}
		style.WriteString(rule.text)
	}
	return style.String()
}

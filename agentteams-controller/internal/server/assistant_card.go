package server

import (
	"net/url"
	"strings"
	"unicode/utf8"
)

// Only these public fields may cross from the private receipt into Matrix.
type assistantCard struct {
	Version        int    `json:"version"`
	Headline       string `json:"headline"`
	Preview        string `json:"preview"`
	ContextSummary string `json:"contextSummary,omitempty"`
	Sources        []struct {
		Label string `json:"label"`
		URL   string `json:"url"`
	} `json:"sources,omitempty"`
	Actions []struct {
		Label string `json:"label"`
		Draft string `json:"draft"`
	} `json:"actions,omitempty"`
}

func (c *assistantCard) valid() bool {
	if c == nil {
		return true
	}
	field := func(s string, n int) bool { return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= n }
	if c.Version != 1 || !field(c.Headline, 80) || !field(c.Preview, 240) || utf8.RuneCountInString(c.ContextSummary) > 400 || len(c.Sources) > 5 || len(c.Actions) > 1 {
		return false
	}
	for _, s := range c.Sources {
		u, err := url.Parse(s.URL)
		if !field(s.Label, 80) || len(s.URL) > 2048 || err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
			return false
		}
	}
	for _, a := range c.Actions {
		if !field(a.Label, 24) || !field(a.Draft, 500) {
			return false
		}
	}
	return true
}

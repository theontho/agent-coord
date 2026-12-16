package main

import (
	"regexp"
	"strings"
)

// Labels often carry what changes from run to run ("PR 2750 linux cert",
// "bench 3f9c2ab"), so each looks new and nothing is learned for it. Runs
// are therefore also counted under the label's kind: the label with numbers
// and commit hashes replaced by "#". A label with too little history of its
// own uses its kind's before falling back to its project's.

var labelVariable = regexp.MustCompile(`(?i)\b[0-9a-f]*[0-9][0-9a-f]{6,}\b|\b[0-9a-f]{6,}[0-9][0-9a-f]*\b|[0-9]+`)

// labelKind is the label without its variable parts; the label itself when
// it has none or nothing else.
func labelKind(label string) string {
	kind := labelVariable.ReplaceAllString(label, "#")
	if strings.Trim(kind, "#-_:./ ") == "" {
		return label
	}
	return kind
}

// learnKeys are the keys a run of label by agent is learned under.
func learnKeys(agent, label string) []runKey {
	keys := []runKey{agentKey(agent, label), anyKey(label)}
	if kind := labelKind(label); kind != label {
		keys = append(keys, anyKey(kind))
	}
	return keys
}

// learnedFrom is the samples to use for x, and where they come from: this
// agent's runs of the label, any agent's, then those of its kind ("label",
// "label", "similar"), the first with enough of them, else the first with any.
func learnedFrom[T any](samples map[runKey][]T, agent, label string, enough int) ([]T, string) {
	var some []T
	from := ""
	for i, key := range []runKey{agentKey(agent, label), anyKey(label), anyKey(labelKind(label))} {
		name := "label"
		if i == 2 {
			name = "similar"
		}
		list := samples[key]
		if len(list) >= enough {
			return list, name
		}
		if len(list) > len(some) {
			some, from = list, name
		}
	}
	return some, from
}

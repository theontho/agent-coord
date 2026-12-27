package main

// Labels often carry what changes from run to run ("PR 2750 linux cert",
// "bench 3f9c2ab"), so each looks new and nothing is learned for it. Runs
// are therefore also counted under the label's kind: the label with numbers
// and commit hashes replaced by "#". A label with too little history of its
// own uses its kind's before falling back to its project's.

func isWordByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isDigitByte(b byte) bool {
	return b >= '0' && b <= '9'
}

func allTrimBytes(b []byte) bool {
	for _, c := range b {
		switch c {
		case '#', '-', '_', ':', '.', '/', ' ':
		default:
			return false
		}
	}
	return true
}

// labelKind is the label without its variable parts; the label itself when
// it has none or nothing else.
//
// Equivalent to:
//
//	kind := regexp.MustCompile(`(?i)\b[0-9a-f]*[0-9][0-9a-f]{6,}\b|\b[0-9a-f]{6,}[0-9][0-9a-f]*\b|[0-9]+`).ReplaceAllString(label, "#")
//	if strings.Trim(kind, "#-_:./ ") == "" { return label }
func labelKind(label string) string {
	hasDigit := false
	for i := 0; i < len(label); i++ {
		if isDigitByte(label[i]) {
			hasDigit = true
			break
		}
	}
	if !hasDigit {
		return label
	}

	var stack [128]byte
	var buf []byte
	if len(label) <= len(stack) {
		buf = stack[:0]
	} else {
		buf = make([]byte, 0, len(label))
	}

	n := len(label)
	for i := 0; i < n; {
		if !isWordByte(label[i]) {
			j := i + 1
			for j < n && !isWordByte(label[j]) {
				j++
			}
			buf = append(buf, label[i:j]...)
			i = j
			continue
		}

		// Maximal \w run [i, j): \b holds at both ends and nowhere inside.
		j := i + 1
		allHex := isHexByte(label[i])
		firstDigit, lastDigit := -1, -1
		if isDigitByte(label[i]) {
			firstDigit, lastDigit = i, i
		}
		for j < n && isWordByte(label[j]) {
			b := label[j]
			if allHex && !isHexByte(b) {
				allHex = false
			}
			if isDigitByte(b) {
				if firstDigit == -1 {
					firstDigit = j
				}
				lastDigit = j
			}
			j++
		}

		wordLen := j - i
		if firstDigit == -1 {
			buf = append(buf, label[i:j]...)
		} else if allHex && wordLen >= 7 && (firstDigit-i <= wordLen-7 || lastDigit-i >= 6) {
			buf = append(buf, '#')
		} else {
			// Neither hex-hash alternative matches this \w-word; replace [0-9]+ runs inside it.
			for k := i; k < j; {
				if isDigitByte(label[k]) {
					k++
					for k < j && isDigitByte(label[k]) {
						k++
					}
					buf = append(buf, '#')
				} else {
					m := k + 1
					for m < j && !isDigitByte(label[m]) {
						m++
					}
					buf = append(buf, label[k:m]...)
					k = m
				}
			}
		}
		i = j
	}

	if allTrimBytes(buf) {
		return label
	}
	return string(buf)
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
	if list := samples[agentKey(agent, label)]; len(list) >= enough {
		return list, "label"
	} else if len(list) > len(some) {
		some, from = list, "label"
	}
	if list := samples[anyKey(label)]; len(list) >= enough {
		return list, "label"
	} else if len(list) > len(some) {
		some, from = list, "label"
	}
	if kind := labelKind(label); kind != label {
		if list := samples[anyKey(kind)]; len(list) >= enough {
			return list, "similar"
		} else if len(list) > len(some) {
			some, from = list, "similar"
		}
	}
	return some, from
}

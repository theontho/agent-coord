package state

import (
	"encoding/json"
	"errors"
	"io/fs"
	"strconv"
)

// Question is a row of a question queue. Owner questions have numeric
// IDs; the coordinator's queue holds agents' questions with text IDs.
type Question struct {
	ID         ID     `json:"id"`
	Agent      string `json:"agent,omitempty"`
	PR         string `json:"pr,omitempty"`
	Question   string `json:"question,omitempty"`
	Default    string `json:"default,omitempty"`
	Asked      string `json:"asked,omitempty"`
	Blocks     string `json:"blocks,omitempty"`
	Answer     string `json:"answer,omitempty"`
	AnsweredAt string `json:"answered_at,omitempty"`
	Extra      Extra  `json:"-"`
}

type plainQuestion Question

func (q *Question) UnmarshalJSON(b []byte) error {
	return decodeKeep(b, (*plainQuestion)(q), &q.Extra)
}
func (q Question) MarshalJSON() ([]byte, error) { return encodeKeep(plainQuestion(q), q.Extra) }

// ID is a JSON string or number kept in its written form: owner
// questions have numeric IDs and agents' questions text IDs; process IDs
// may be either.
type ID struct {
	text   string
	number bool
}

// NumberID is a numeric ID.
func NumberID(n int) ID { return ID{strconv.Itoa(n), true} }

// TextID is a text ID.
func TextID(s string) ID { return ID{s, false} }

func (id ID) String() string { return id.text }

// Number returns a numeric ID's value.
func (id ID) Number() (int, bool) {
	if !id.number {
		return 0, false
	}
	n, err := strconv.Atoi(id.text)
	return n, err == nil
}

// IsZero reports an unset ID (for omitempty).
func (id ID) IsZero() bool { return id == ID{} }

func (id ID) MarshalJSON() ([]byte, error) {
	if id.number {
		return []byte(id.text), nil
	}
	return appendJSONString(nil, id.text), nil
}

func (id *ID) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		id.number = false
		return json.Unmarshal(b, &id.text)
	}
	if string(b) == "null" {
		*id = ID{}
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*id = ID{n.String(), true}
	return nil
}

// LoadQuestions reads a question queue; a missing file is an empty queue.
func LoadQuestions(path string) ([]Question, error) {
	var qs []Question
	if err := ReadJSON(path, &qs); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if qs == nil {
		qs = []Question{}
	}
	return qs, nil
}

// SaveQuestions writes a question queue atomically.
func SaveQuestions(path string, qs []Question) error { return WriteJSON(path, nonNil(qs)) }

package fts

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kljensen/snowball"
)

// stop words — common English words that add no search value
var stopWords = map[string]bool{
	"the": true, "is": true, "a": true, "an": true, "and": true, "or": true,
	"but": true, "in": true, "on": true, "at": true, "to": true, "for": true,
	"of": true, "with": true, "by": true, "from": true, "up": true, "about": true,
	"into": true, "through": true, "this": true, "that": true, "these": true,
	"those": true, "it": true, "its": true, "be": true, "was": true, "were": true,
	"are": true, "been": true, "have": true, "has": true, "had": true, "do": true,
	"does": true, "did": true, "will": true, "would": true, "could": true, "should": true,
	"may": true, "might": true, "can": true, "as": true, "if": true, "then": true,
}

// ScoredID is a scored search result.
type ScoredID struct {
	ID    [16]byte
	Score float64
}

type Index struct {
	v2 V2Backend
}

func tokenizeRaw(text string) []string {
	tokens := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	result := tokens[:0]
	for _, t := range tokens {
		if len(t) < 2 {
			continue
		}
		if stopWords[t] {
			continue
		}
		if len(t) > 64 && utf8.RuneCountInString(t) > 64 {
			t = string([]rune(t)[:64])
		}
		result = append(result, t)
	}
	return result
}

// Tokenize applies tokenizeRaw then Porter2 stemming.
// New engrams are indexed with stemmed tokens via this function.
func Tokenize(text string) []string {
	tokens := tokenizeRaw(text)
	for i, token := range tokens {
		tokens[i] = stem(token)
	}
	return tokens
}

func stem(token string) string {
	stemmed, err := snowball.Stem(token, "english", true)
	if err != nil || stemmed == "" {
		return token
	}
	return stemmed
}

type Document struct {
	Concept   string
	CreatedBy string
	Content   string
	Tags      []string
}

func (idx *Index) HasPostings(ws [8]byte, id [16]byte, doc Document) (bool, error) {
	return idx.hasV2Postings(ws, id, doc)
}

func (idx *Index) Search(ctx context.Context, ws [8]byte, query string, topK int) ([]ScoredID, error) {
	hits, _, err := idx.searchV2(ctx, ws, query, topK, 0, false, nil)
	return hits, err
}

func (idx *Index) SearchLive(ctx context.Context, ws [8]byte, query string, topK int, retired func([16]byte) bool, shadowBudget int) (live, shadows []ScoredID, err error) {
	return idx.searchV2(ctx, ws, query, topK, shadowBudget, true, retired)
}

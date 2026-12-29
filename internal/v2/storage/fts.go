package storage

import (
	"errors"
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cockroachdb/pebble"
	"github.com/kljensen/snowball"
	"github.com/scrypster/muninndb/internal/rankorder"
	"github.com/scrypster/muninndb/internal/v2/codec"
	"github.com/scrypster/muninndb/internal/v2/prefix"
)

const (
	ftsK1 = 1.2
	ftsB  = 0.75

	ftsFieldConcept   uint8 = 1
	ftsFieldTags      uint8 = 2
	ftsFieldContent   uint8 = 3
	ftsFieldCreatedBy uint8 = 4

	ftsWeightConcept   = 3.0
	ftsWeightTags      = 2.0
	ftsWeightContent   = 1.0
	ftsWeightCreatedBy = 0.5
)

var ftsStopWords = map[string]bool{
	"the": true, "is": true, "a": true, "an": true, "and": true, "or": true,
	"but": true, "in": true, "on": true, "at": true, "to": true, "for": true,
	"of": true, "with": true, "by": true, "from": true, "up": true, "about": true,
	"into": true, "through": true, "this": true, "that": true, "these": true,
	"those": true, "it": true, "its": true, "be": true, "was": true, "were": true,
	"are": true, "been": true, "have": true, "has": true, "had": true, "do": true,
	"does": true, "did": true, "will": true, "would": true, "could": true, "should": true,
	"may": true, "might": true, "can": true, "as": true, "if": true, "then": true,
}

type FTSDocument struct {
	Concept   string
	CreatedBy string
	Content   string
	Tags      []string
}

func tokenizeFTS(text string) []string {
	raw := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	out := raw[:0]
	for _, tok := range raw {
		if len(tok) < 2 || ftsStopWords[tok] {
			continue
		}
		if len(tok) > 64 && utf8.RuneCountInString(tok) > 64 {
			tok = string([]rune(tok)[:64])
		}
		stemmed, err := snowball.Stem(tok, "english", true)
		if err == nil && stemmed != "" {
			tok = stemmed
		}
		out = append(out, tok)
	}
	return out
}

func BuildDocLedger(doc FTSDocument) codec.FTSDocLedger {
	counts := make(map[string][5]uint16)
	var docLen uint32
	addField := func(text string, field uint8) {
		for _, term := range tokenizeFTS(text) {
			fc := counts[term]
			if fc[field] < math.MaxUint16 {
				fc[field]++
			}
			counts[term] = fc
			docLen++
		}
	}
	addField(doc.Concept, ftsFieldConcept)
	addField(doc.CreatedBy, ftsFieldCreatedBy)
	addField(doc.Content, ftsFieldContent)
	for _, tag := range doc.Tags {
		addField(tag, ftsFieldTags)
	}
	if len(counts) == 0 {
		return codec.FTSDocLedger{DocLen: 0}
	}
	terms := make([]codec.FTSTermEntry, 0, len(counts))
	for term, fc := range counts {
		terms = append(terms, codec.FTSTermEntry{Term: strings.Clone(term), FieldCounts: fc})
	}
	sort.Slice(terms, func(i, j int) bool {
		return terms[i].Term < terms[j].Term
	})
	return codec.FTSDocLedger{DocLen: docLen, Terms: terms}
}

func termTrigrams(term string) []string {
	if len(term) < 3 {
		return nil
	}
	seen := make(map[string]struct{}, len(term)-2)
	out := make([]string, 0, len(term)-2)
	for i := 0; i+2 < len(term); i++ {
		tri := term[i : i+3]
		if _, ok := seen[tri]; !ok {
			seen[tri] = struct{}{}
			out = append(out, tri)
		}
	}
	return out
}

func ftsFieldWeight(field uint8) float64 {
	switch field {
	case ftsFieldConcept:
		return ftsWeightConcept
	case ftsFieldTags:
		return ftsWeightTags
	case ftsFieldContent:
		return ftsWeightContent
	case ftsFieldCreatedBy:
		return ftsWeightCreatedBy
	default:
		return 1.0
	}
}

func readFTSStatsScratch(s *cmdScratch, scope prefix.Scope) (codec.FTSStats, bool, error) {
	raw, found, err := s.Get(prefix.FTSStatsKey(scope))
	if err != nil || !found {
		return codec.FTSStats{}, found, err
	}
	st, err := codec.DecodeFTSStats(raw)
	return st, true, err
}

func readFTSTermDFScratch(s *cmdScratch, scope prefix.Scope, term string) (uint64, bool, error) {
	raw, found, err := s.Get(prefix.FTSTermDFKey(scope, term))
	if err != nil || !found {
		return 0, found, err
	}
	df, err := codec.DecodeFTSTermDF(raw)
	return df, true, err
}

func readFTSDocLedgerScratch(s *cmdScratch, scope prefix.Scope, id [16]byte) (codec.FTSDocLedger, bool, error) {
	raw, found, err := s.Get(prefix.FTSDocLedgerKey(scope, id))
	if err != nil || !found {
		return codec.FTSDocLedger{}, found, err
	}
	l, err := codec.DecodeFTSDocLedger(raw)
	return l, true, err
}

func applyFTSUpsert(s *cmdScratch, scope prefix.Scope, id [16]byte, next codec.FTSDocLedger) error {
	oldLedger, hadOld, err := readFTSDocLedgerScratch(s, scope, id)
	if err != nil {
		return err
	}
	stats, _, err := readFTSStatsScratch(s, scope)
	if err != nil {
		return err
	}

	oldMap := make(map[string][5]uint16, len(oldLedger.Terms))
	oldTrigrams := make(map[string]int)
	for _, entry := range oldLedger.Terms {
		oldMap[entry.Term] = entry.FieldCounts
		for _, tri := range termTrigrams(entry.Term) {
			oldTrigrams[tri]++
		}
	}

	nextMap := make(map[string][5]uint16, len(next.Terms))
	nextTrigrams := make(map[string]int)
	for _, entry := range next.Terms {
		nextMap[entry.Term] = entry.FieldCounts
		for _, tri := range termTrigrams(entry.Term) {
			nextTrigrams[tri]++
		}
	}

	marker := codec.EncodeMarker()

	for _, entry := range oldLedger.Terms {
		nextFC, retained := nextMap[entry.Term]
		for field := ftsFieldConcept; field <= ftsFieldCreatedBy; field++ {
			if entry.FieldCounts[field] > 0 && (!retained || nextFC[field] == 0) {
				s.Delete(prefix.FTSPostingKey(scope, entry.Term, field, id))
			}
		}
		if !retained {
			deltaVocab, err := adjustFTSTermDFScratch(s, scope, entry.Term, -1)
			if err != nil {
				return err
			}
			applyVocabDelta(&stats.VocabSize, deltaVocab)
		}
	}

	for tri := range oldTrigrams {
		if nextTrigrams[tri] == 0 {
			s.Delete(prefix.FTSTrigramKey(scope, tri, id))
		}
	}

	for _, entry := range next.Terms {
		_, wasPresent := oldMap[entry.Term]
		for field := ftsFieldConcept; field <= ftsFieldCreatedBy; field++ {
			if entry.FieldCounts[field] > 0 {
				enc, err := codec.EncodeFTSPosting(codec.FTSPosting{
					TF:     float32(entry.FieldCounts[field]),
					Field:  field,
					DocLen: next.DocLen,
				})
				if err != nil {
					return err
				}
				s.Set(prefix.FTSPostingKey(scope, entry.Term, field, id), enc)
			}
		}
		if !wasPresent {
			deltaVocab, err := adjustFTSTermDFScratch(s, scope, entry.Term, 1)
			if err != nil {
				return err
			}
			applyVocabDelta(&stats.VocabSize, deltaVocab)
		}
	}

	for tri := range nextTrigrams {
		if oldTrigrams[tri] == 0 {
			s.Set(prefix.FTSTrigramKey(scope, tri, id), marker)
		}
	}

	encLedger, err := codec.EncodeFTSDocLedger(next)
	if err != nil {
		return err
	}
	s.Set(prefix.FTSDocLedgerKey(scope, id), encLedger)

	if !hadOld {
		stats.TotalDocs++
		stats.TotalTokenLen += uint64(next.DocLen)
	} else {
		if stats.TotalTokenLen >= uint64(oldLedger.DocLen) {
			stats.TotalTokenLen -= uint64(oldLedger.DocLen)
		} else {
			stats.TotalTokenLen = 0
		}
		stats.TotalTokenLen += uint64(next.DocLen)
	}

	encStats, err := codec.EncodeFTSStats(stats)
	if err != nil {
		return err
	}
	s.Set(prefix.FTSStatsKey(scope), encStats)
	return nil
}

func applyFTSDelete(s *cmdScratch, scope prefix.Scope, id [16]byte) error {
	oldLedger, hadOld, err := readFTSDocLedgerScratch(s, scope, id)
	if err != nil || !hadOld {
		return err
	}
	stats, _, err := readFTSStatsScratch(s, scope)
	if err != nil {
		return err
	}

	oldTrigrams := make(map[string]struct{})
	for _, entry := range oldLedger.Terms {
		for field := ftsFieldConcept; field <= ftsFieldCreatedBy; field++ {
			if entry.FieldCounts[field] > 0 {
				s.Delete(prefix.FTSPostingKey(scope, entry.Term, field, id))
			}
		}
		for _, tri := range termTrigrams(entry.Term) {
			oldTrigrams[tri] = struct{}{}
		}
		deltaVocab, err := adjustFTSTermDFScratch(s, scope, entry.Term, -1)
		if err != nil {
			return err
		}
		applyVocabDelta(&stats.VocabSize, deltaVocab)
	}
	for tri := range oldTrigrams {
		s.Delete(prefix.FTSTrigramKey(scope, tri, id))
	}
	s.Delete(prefix.FTSDocLedgerKey(scope, id))

	if stats.TotalDocs > 0 {
		stats.TotalDocs--
	}
	if stats.TotalTokenLen >= uint64(oldLedger.DocLen) {
		stats.TotalTokenLen -= uint64(oldLedger.DocLen)
	} else {
		stats.TotalTokenLen = 0
	}
	encStats, err := codec.EncodeFTSStats(stats)
	if err != nil {
		return err
	}
	s.Set(prefix.FTSStatsKey(scope), encStats)
	return nil
}

func adjustFTSTermDFScratch(s *cmdScratch, scope prefix.Scope, term string, delta int64) (int64, error) {
	df, existed, err := readFTSTermDFScratch(s, scope, term)
	if err != nil {
		return 0, err
	}
	switch {
	case delta > 0:
		nextDF := df + uint64(delta)
		enc, err := codec.EncodeFTSTermDF(nextDF)
		if err != nil {
			return 0, err
		}
		s.Set(prefix.FTSTermDFKey(scope, term), enc)
		if !existed || df == 0 {
			return 1, nil
		}
		return 0, nil
	case delta < 0:
		if !existed || df == 0 {
			return 0, nil
		}
		dec := uint64(-delta)
		if df <= dec {
			s.Delete(prefix.FTSTermDFKey(scope, term))
			return -1, nil
		}
		enc, err := codec.EncodeFTSTermDF(df - dec)
		if err != nil {
			return 0, err
		}
		s.Set(prefix.FTSTermDFKey(scope, term), enc)
		return 0, nil
	default:
		return 0, nil
	}
}

func applyVocabDelta(vocab *uint64, delta int64) {
	if delta > 0 {
		*vocab += uint64(delta)
	} else if delta < 0 {
		dec := uint64(-delta)
		if *vocab <= dec {
			*vocab = 0
		} else {
			*vocab -= dec
		}
	}
}

func searchFTS(r pebble.Reader, scope prefix.Scope, query string, topK int, retired func([16]byte) (bool, error), shadowBudget int) ([]ScoredID, []ScoredID, error) {
	tokens := tokenizeFTS(query)
	if len(tokens) == 0 {
		return nil, nil, nil
	}

	var stats codec.FTSStats
	rawStats, closer, err := r.Get(prefix.FTSStatsKey(scope))
	switch {
	case err == nil:
		stats, err = codec.DecodeFTSStats(rawStats)
		closer.Close()
		if err != nil {
			return nil, nil, err
		}
	case errors.Is(err, pebble.ErrNotFound):
		stats = codec.FTSStats{TotalDocs: 1, TotalTokenLen: 100}
	default:
		return nil, nil, err
	}

	nDocs := float64(stats.TotalDocs)
	if nDocs < 1 {
		nDocs = 1
	}
	avgdl := stats.AvgDocLen()
	idfMax := math.Log((nDocs+0.5)/0.5 + 1)

	numer := make(map[[16]byte]float64, len(tokens)*16)
	var denom float64
	seen := make(map[string]bool, len(tokens))

	for _, term := range tokens {
		if seen[term] {
			continue
		}
		seen[term] = true

		rawDF, dfCloser, dfErr := r.Get(prefix.FTSTermDFKey(scope, term))
		switch {
		case errors.Is(dfErr, pebble.ErrNotFound):
			denom += idfMax
			continue
		case dfErr != nil:
			return nil, nil, dfErr
		}
		dfVal, decErr := codec.DecodeFTSTermDF(rawDF)
		dfCloser.Close()
		if decErr != nil {
			return nil, nil, decErr
		}
		if dfVal == 0 {
			denom += idfMax
			continue
		}

		df := float64(dfVal)
		effN := nDocs
		if effN < df {
			effN = df
		}
		idf := math.Log((effN-df+0.5)/(df+0.5) + 1)
		denom += idf

		termPrefix := prefix.FTSPostingTermPrefix(scope, term)
		it, err := r.NewIter(&pebble.IterOptions{
			LowerBound: termPrefix,
			UpperBound: prefix.PrefixUpperBound(termPrefix),
		})
		if err != nil {
			return nil, nil, err
		}
		covRaw := make(map[[16]byte]float64, 16)
		for it.First(); it.Valid(); it.Next() {
			_, _, _, id, parseErr := prefix.ParseFTSPostingKey(it.Key())
			if parseErr != nil {
				continue
			}
			pv, pvErr := codec.DecodeFTSPosting(it.Value())
			if pvErr != nil {
				it.Close()
				return nil, nil, pvErr
			}
			tf := float64(pv.TF)
			dl := float64(pv.DocLen)
			if dl < 1 {
				dl = avgdl
			}
			tfNorm := tf * (ftsK1 + 1) / (tf + ftsK1*(1-ftsB+ftsB*dl/avgdl))
			weighted := tfNorm * ftsFieldWeight(pv.Field)
			if math.IsNaN(weighted) || math.IsInf(weighted, 0) {
				continue
			}
			covRaw[id] += weighted
		}
		iterErr := it.Error()
		closeErr := it.Close()
		if iterErr != nil {
			return nil, nil, iterErr
		}
		if closeErr != nil {
			return nil, nil, closeErr
		}

		for id, raw := range covRaw {
			cov := raw / (ftsK1 + 1)
			if cov > 1 {
				cov = 1
			}
			numer[id] += idf * cov
		}
	}

	if denom <= 0 || len(numer) == 0 {
		return nil, nil, nil
	}

	all := make([]ScoredID, 0, len(numer))
	for id, n := range numer {
		all = append(all, ScoredID{ID: id, Score: n / denom})
	}
	sortScoredIDs(all)

	if retired == nil {
		if topK > 0 && len(all) > topK {
			all = all[:topK]
		}
		return all, nil, nil
	}

	var live, shadows []ScoredID
	for _, r := range all {
		isRet, err := retired(r.ID)
		if err != nil {
			return nil, nil, err
		}
		if isRet {
			if len(shadows) < shadowBudget {
				shadows = append(shadows, r)
			}
			continue
		}
		if topK > 0 && len(live) >= topK {
			if len(shadows) >= shadowBudget {
				break
			}
			continue
		}
		live = append(live, r)
	}
	return live, shadows, nil
}

func sortScoredIDs(s []ScoredID) {
	sort.Slice(s, func(i, j int) bool {
		if s[i].Score != s[j].Score {
			return s[i].Score > s[j].Score
		}
		return rankorder.Before(s[i].ID, s[j].ID)
	})
}

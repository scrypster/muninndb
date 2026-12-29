package calibration

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

const corpusDigest = "9fc604395c5978abf644c434b5967514389c6782a6a886aefc9667c69871be68"
const estimatorVersion = 1

type Corpus struct {
	digest      [32]byte
	texts       []string
	domains     []string
	distinctive [][]string
}

func (c *Corpus) SHA256() [32]byte { return c.digest }

func terms(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

func LoadCorpus(r io.Reader) (*Corpus, error) {
	hash := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(r, hash))
	counts := make(map[string]int)
	frequency := make(map[string]int)
	c := new(Corpus)
	for scanner.Scan() {
		var row struct{ Domain, Text string }
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			return nil, err
		}
		if row.Domain == "" || row.Text == "" || counts[row.Domain] >= 8 || len(counts) > 20 {
			return nil, errors.New("invalid calibration corpus row")
		}
		counts[row.Domain]++
		c.texts = append(c.texts, row.Text)
		c.domains = append(c.domains, row.Domain)
		for _, term := range terms(row.Text) {
			frequency[term]++
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(c.texts) != 160 || len(counts) != 20 || hex.EncodeToString(hash.Sum(nil)) != corpusDigest {
		return nil, errors.New("expected the canonical 20-domain calibration corpus")
	}
	copy(c.digest[:], hash.Sum(nil))
	for _, text := range c.texts {
		var distinct []string
		for _, term := range terms(text) {
			if frequency[term] <= 2 && utf8.RuneCountInString(term) >= 5 {
				distinct = append(distinct, term)
			}
		}
		c.distinctive = append(c.distinctive, distinct)
	}
	return c, nil
}

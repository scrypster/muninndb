package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"
)

var ErrBudgetTooSmall = errors.New("max_bytes budget too small")

func budgetTooSmallError(requested, minRequired int) error {
	return &Error{
		Code:    CodeInvalidArgument,
		Message: fmt.Sprintf("invalid params: max_bytes (%d) is smaller than minimum response envelope (%d bytes); increase max_bytes to at least %d", requested, minRequired, minRequired),
		Cause:   ErrBudgetTooSmall,
		Fields:  []string{"max_bytes"},
	}
}

const (
	MCPMaxPageBytes           = 16384
	DefaultTransportPageBytes = 256 * 1024
	MinTransportPageBytes     = 2 * 1024
	MaxTransportPageBytes     = 1024 * 1024
)

func ResolveMCPBudget(requested int) int {
	if requested <= 0 || requested > MCPMaxPageBytes {
		return MCPMaxPageBytes
	}
	if requested < 512 {
		return 512
	}
	return requested
}

func ResolveTransportBudget(requested int) int {
	if requested <= 0 {
		return DefaultTransportPageBytes
	}
	if requested < MinTransportPageBytes {
		return MinTransportPageBytes
	}
	if requested > MaxTransportPageBytes {
		return MaxTransportPageBytes
	}
	return requested
}

func TruncateUTF8Runes(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(s) > 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

func ReadContinuation(id string) string {
	return fmt.Sprintf("muninn_read(%s)", id)
}

type PageSpec[T any, E any] struct {
	Items          []T
	HasMoreAfter   bool
	MaxBytes       int
	BuildEnvelope  func(items []T, nextCursor string, truncated bool) E
	MakeCursor     func(lastItem T) (string, error)
	ShrinkRow      func(item T, previewBytes int) T
	ShrinkEnvelope func(env E, maxFieldBytes int) E
	MeasureWire    func(env E) (int, error)
}

type EncodedPage[T any, E any] struct {
	Envelope   E
	Items      []T
	NextCursor string
	Truncated  bool
	WireBytes  int
}

func EncodePage[T any, E any](spec PageSpec[T, E]) (EncodedPage[T, E], error) {
	measure := spec.MeasureWire
	if measure == nil {
		measure = func(env E) (int, error) {
			b, err := json.Marshal(env)
			if err != nil {
				return 0, err
			}
			return len(b), nil
		}
	}
	fitEnvelope := func(env E, n int) (E, int, error) {
		if spec.MaxBytes <= 0 || n <= spec.MaxBytes {
			return env, n, nil
		}
		if spec.ShrinkEnvelope == nil {
			var zero E
			return zero, n, budgetTooSmallError(spec.MaxBytes, n)
		}
		eLo, eHi := 0, spec.MaxBytes
		var fitEnv E
		fitBytes := n
		found := false
		for eLo <= eHi {
			mid := eLo + (eHi-eLo)/2
			cand := spec.ShrinkEnvelope(env, mid)
			cn, cErr := measure(cand)
			if cErr != nil {
				var zero E
				return zero, 0, cErr
			}
			if cn <= spec.MaxBytes {
				found = true
				fitEnv = cand
				fitBytes = cn
				eLo = mid + 1
			} else {
				eHi = mid - 1
			}
		}
		if !found {
			var zero E
			return zero, fitBytes, budgetTooSmallError(spec.MaxBytes, fitBytes)
		}
		return fitEnv, fitBytes, nil
	}

	if len(spec.Items) == 0 {
		env := spec.BuildEnvelope(spec.Items, "", false)
		n, err := measure(env)
		if err != nil {
			return EncodedPage[T, E]{}, err
		}
		env, n, err = fitEnvelope(env, n)
		if err != nil {
			return EncodedPage[T, E]{}, err
		}
		return EncodedPage[T, E]{
			Envelope:  env,
			Items:     spec.Items,
			Truncated: false,
			WireBytes: n,
		}, nil
	}

	buildAndMeasure := func(items []T, more bool) (E, string, int, error) {
		var cursor string
		if more && spec.MakeCursor != nil && len(items) > 0 {
			var err error
			cursor, err = spec.MakeCursor(items[len(items)-1])
			if err != nil {
				var zero E
				return zero, "", 0, err
			}
		}
		env := spec.BuildEnvelope(items, cursor, more)
		n, err := measure(env)
		return env, cursor, n, err
	}

	envAll, curAll, bytesAll, err := buildAndMeasure(spec.Items, spec.HasMoreAfter)
	if err != nil {
		return EncodedPage[T, E]{}, err
	}
	if spec.MaxBytes <= 0 || bytesAll <= spec.MaxBytes {
		return EncodedPage[T, E]{
			Envelope:   envAll,
			Items:      spec.Items,
			NextCursor: curAll,
			Truncated:  spec.HasMoreAfter,
			WireBytes:  bytesAll,
		}, nil
	}

	lo, hi := 1, len(spec.Items)
	bestCount := 0
	var bestEnv E
	var bestCursor string
	var bestBytes int

	for lo <= hi {
		mid := lo + (hi-lo)/2
		more := spec.HasMoreAfter || mid < len(spec.Items)
		env, cur, n, mErr := buildAndMeasure(spec.Items[:mid], more)
		if mErr != nil {
			return EncodedPage[T, E]{}, mErr
		}
		if n <= spec.MaxBytes {
			bestCount = mid
			bestEnv = env
			bestCursor = cur
			bestBytes = n
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}

	if bestCount > 0 {
		more := spec.HasMoreAfter || bestCount < len(spec.Items)
		return EncodedPage[T, E]{
			Envelope:   bestEnv,
			Items:      spec.Items[:bestCount],
			NextCursor: bestCursor,
			Truncated:  more,
			WireBytes:  bestBytes,
		}, nil
	}

	more := spec.HasMoreAfter || len(spec.Items) > 1
	if spec.ShrinkRow == nil {
		row := spec.Items[:1]
		env, cur, n, mErr := buildAndMeasure(row, more)
		if mErr != nil {
			return EncodedPage[T, E]{}, mErr
		}
		env, n, mErr = fitEnvelope(env, n)
		if mErr != nil {
			return EncodedPage[T, E]{}, mErr
		}
		return EncodedPage[T, E]{
			Envelope:   env,
			Items:      row,
			NextCursor: cur,
			Truncated:  more,
			WireBytes:  n,
		}, nil
	}

	pLo, pHi := 0, spec.MaxBytes
	bestPreview := 0
	var bestMinRow T
	foundFit := false

	for pLo <= pHi {
		mid := pLo + (pHi-pLo)/2
		shrunk := spec.ShrinkRow(spec.Items[0], mid)
		env, cur, n, mErr := buildAndMeasure([]T{shrunk}, more)
		if mErr != nil {
			return EncodedPage[T, E]{}, mErr
		}
		if n <= spec.MaxBytes {
			foundFit = true
			bestPreview = mid
			bestMinRow = shrunk
			bestEnv = env
			bestCursor = cur
			bestBytes = n
			pLo = mid + 1
		} else {
			pHi = mid - 1
		}
	}
	if !foundFit {
		bestMinRow = spec.ShrinkRow(spec.Items[0], 0)
		var mErr error
		bestEnv, bestCursor, bestBytes, mErr = buildAndMeasure([]T{bestMinRow}, more)
		if mErr != nil {
			return EncodedPage[T, E]{}, mErr
		}
		bestEnv, bestBytes, mErr = fitEnvelope(bestEnv, bestBytes)
		if mErr != nil {
			return EncodedPage[T, E]{}, mErr
		}
	}
	_ = bestPreview

	return EncodedPage[T, E]{
		Envelope:   bestEnv,
		Items:      []T{bestMinRow},
		NextCursor: bestCursor,
		Truncated:  more,
		WireBytes:  bestBytes,
	}, nil
}

package consolidate

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FeedbackSummarizer can retry a rejected draft using the coverage errors.
type FeedbackSummarizer interface {
	Summarizer
	SummarizeWithFeedback(ctx context.Context, sources []string, violations string) (string, error)
}

const MaxRepairAttempts = 2
const LedgerMarker = "Числа источников:"

var credentialTokenRe = regexp.MustCompile(`[A-Za-z0-9]{8,}`)
var numberUnitRe = regexp.MustCompile(`\d+(?:[.:]\d+)+|\d+`)

// Treat long mixed-case tokens with digits as opaque credentials when
// checking entity coverage. They must never be added to the number ledger.
func secretShaped(tok string) bool {
	if len(tok) < 8 {
		return false
	}
	hasDigit, hasLower, hasUpper := false, false, false
	for _, r := range tok {
		switch {
		case unicode.IsDigit(r):
			hasDigit = true
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsLower(r):
			hasLower = true
		}
	}
	return hasDigit && hasLower && hasUpper
}

func cascadeEntity(tok string) bool {
	switch strings.ToLower(tok) {
	case "port", "id", "invalid":
		return false
	}
	return isEntityToken(tok) && !secretShaped(tok)
}

// Keep composite numbers such as times and IP addresses intact. Ignore
// long digit sequences embedded in identifiers.
func numberUnits(texts ...string) map[string]bool {
	set := map[string]bool{}
	for _, t := range texts {
		// Remove only the matched opaque token. The same number may
		// still appear independently in another fact.
		t = entityCompoundRe.ReplaceAllStringFunc(t, func(run string) string {
			for _, tok := range credentialTokenRe.FindAllString(run, -1) {
				if secretShaped(tok) {
					return ""
				}
			}
			return run
		})
		for _, loc := range numberUnitRe.FindAllStringIndex(t, -1) {
			unit := t[loc[0]:loc[1]]
			if !strings.ContainsAny(unit, ".:") && len(unit) >= 3 && isIdentifierEmbedded(t, loc[0]) {
				continue
			}
			set[unit] = true
		}
	}
	return set
}

// isIdentifierEmbedded reports whether the digit run starting at index i sits
// inside a name: a letter directly before it (id_ed25519, f427778) or a [-_.]
// glue chained to a letter (redis-170-test).
func isIdentifierEmbedded(t string, i int) bool {
	if i == 0 {
		return false
	}
	prev, size := utf8.DecodeLastRuneInString(t[:i])
	if unicode.IsLetter(prev) {
		return true
	}
	before, _ := utf8.DecodeLastRuneInString(t[:i-size])
	return strings.ContainsRune("-_.", prev) && unicode.IsLetter(before)
}

// A host:port may be restated as two separate values. Keep the order of
// each dotted address, so swapping octets cannot create a new address.
func unitCovered(unit string, units map[string]bool) bool {
	if units[unit] {
		return true
	}
	host, port, hasPort := strings.Cut(unit, ":")
	if hasPort && strings.Contains(host, ".") && units[host] && units[port] {
		return true
	}
	for candidate := range units {
		h, p, ok := strings.Cut(candidate, ":")
		if ok && strings.Contains(h, ".") && (unit == h || unit == p) {
			return true
		}
	}
	return false
}

// repairSummary is used only with a configured gate. The initial request
// is charged by Run. Every retry consumes the same per-run budget.
func repairSummary(ctx context.Context, s Summarizer, sources []string, retries int, calls *int) (string, error) {
	out, err := s.Summarize(ctx, sources)
	if err != nil {
		return "", err
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return "", errors.New("consolidate: empty summary")
	}
	violation := CoverageViolations(sources, out)
	if fs, ok := s.(FeedbackSummarizer); ok {
		for i := 0; i < retries && violation != ""; i++ {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			*calls++
			repaired, err := fs.SummarizeWithFeedback(ctx, sources, violation)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(repaired) == "" {
				break
			}
			out = strings.TrimSpace(repaired)
			violation = CoverageViolations(sources, out)
		}
	}
	if violation == "" {
		return out, nil
	}
	if missing := droppedNumberUnits(sources, out); len(missing) > 0 {
		out += "\n\n" + LedgerMarker + " " + strings.Join(missing, ", ")
		violation = CoverageViolations(sources, out)
		if violation == "" {
			return out, nil
		}
	}
	return "", errors.New(violation)
}

// CoverageViolations describes the first class of missing or invented facts.
func CoverageViolations(sources []string, out string) string {
	srcUnits := numberUnits(sources...)
	outUnits := numberUnits(out)

	tokCompound, compoundFrags, exemptEnts := entityCompounds(sources...)

	var dropped []string
	for u := range srcUnits {
		if !unitCovered(u, outUnits) {
			dropped = append(dropped, u)
		}
	}
	if len(dropped) > 0 {
		sort.Strings(dropped)
		return fmt.Sprintf("consolidate: summary dropped source numbers %v", dropped)
	}

	var invented []string
	for u := range outUnits {
		if !unitCovered(u, srcUnits) {
			invented = append(invented, u)
		}
	}
	if len(invented) > 0 {
		sort.Strings(invented)
		return fmt.Sprintf("consolidate: summary invented numbers %v", invented)
	}

	srcEnts := cascadeEntities(sources...)
	outEnts := cascadeEntities(out)
	var droppedEnts []string
	for e := range srcEnts {
		if exemptEnts[e] || outEnts[e] {
			continue
		}
		if cid, ok := tokCompound[e]; ok {
			covered := false
			for _, sib := range compoundFrags[cid] {
				if outEnts[sib] {
					covered = true
					break
				}
			}
			if covered {
				continue
			}
		}
		droppedEnts = append(droppedEnts, e)
	}
	if n := len(srcEnts); n > 0 {
		if frac := float64(len(droppedEnts)) / float64(n); frac > MaxEntityDropFraction {
			sort.Strings(droppedEnts)
			return fmt.Sprintf("consolidate: summary dropped %d/%d source entities (%.0f%% > %.0f%%): %v",
				len(droppedEnts), n, frac*100, MaxEntityDropFraction*100, droppedEnts)
		}
	}
	return ""
}

// droppedNumberUnits returns the sorted source numeric units missing from out —
// exactly what the ledger tail appends.
func droppedNumberUnits(sources []string, out string) []string {
	outUnits := numberUnits(out)

	srcUnits := numberUnits(sources...)
	var missing []string
	for u := range srcUnits {
		if !unitCovered(u, outUnits) {
			missing = append(missing, u)
		}
	}
	sort.Strings(missing)
	return missing
}

func cascadeEntities(texts ...string) map[string]bool {
	set := tokenSet(entityRe, texts...)
	for tok := range set {
		if !cascadeEntity(tok) {
			delete(set, tok)
		}
	}
	return set
}

var entityCompoundRe = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9@!_./-]*`)

// Compound identifiers may be abbreviated. Exempt fragments of opaque
// credentials so the model is never asked to repeat them.
func entityCompounds(texts ...string) (tokCompound map[string]string, compoundFrags map[string][]string, exempt map[string]bool) {
	tokCompound = map[string]string{}
	compoundFrags = map[string][]string{}
	exempt = map[string]bool{}
	for _, t := range texts {
		for _, run := range entityCompoundRe.FindAllString(t, -1) {
			var frags []string
			secret := false
			seen := map[string]bool{}
			for _, m := range entityRe.FindAllString(run, -1) {
				if seen[m] {
					continue
				}
				if cascadeEntity(m) {
					seen[m] = true
					frags = append(frags, m)
				} else if secretShaped(m) {
					seen[m] = true
					frags = append(frags, m)
					secret = true
				}
			}
			switch {
			case secret:
				for _, f := range frags {
					exempt[f] = true
				}
			case len(frags) >= 2:
				for _, f := range frags {
					if _, exists := tokCompound[f]; !exists {
						tokCompound[f] = run
					}
				}
				compoundFrags[run] = frags
			}
		}
	}
	return tokCompound, compoundFrags, exempt
}

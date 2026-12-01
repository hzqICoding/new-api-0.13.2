package cachepolicy

import (
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

// Only adjust linear cr terms in the supported two-tier pricing grammar.
// Logging the transformed expression also freezes the actual coefficients for R2.
const decimalRate = `[0-9]+(?:\.[0-9]+)?`
const linearRate = `(?:p|c|cc|cr)\s*\*\s*` + decimalRate
const tierRate = `tier\(\s*"[^"]+"\s*,\s*` + linearRate + `(?:\s*\+\s*` + linearRate + `)*\s*\)`

var cacheShape = regexp.MustCompile(`^\s*len\s*<=\s*272000\s*\?\s*` + tierRate + `\s*:\s*` + tierRate + `\s*$`)
var cacheTerm = regexp.MustCompile(`\bcr\s*\*\s*(` + decimalRate + `)`)

func AdjustExpression(base string, factor float64) (string, error) {
	if factor == 0 || factor == 1 {
		return base, nil
	}
	if !cacheShape.MatchString(base) {
		return "", fmt.Errorf("unsupported cache pricing expression")
	}
	for _, tier := range strings.SplitN(base, ":", 2) {
		if len(cacheTerm.FindAllString(tier, -1)) != 1 {
			return "", fmt.Errorf("missing or ambiguous cache read price")
		}
	}
	scale, _ := new(big.Rat).SetString(strconv.FormatFloat(factor, 'f', -1, 64))
	return cacheTerm.ReplaceAllStringFunc(base, func(term string) string {
		coefficient := cacheTerm.FindStringSubmatch(term)[1]
		price, _ := new(big.Rat).SetString(coefficient)
		places := 2
		if _, frac, ok := strings.Cut(coefficient, "."); ok {
			places += len(frac)
		}
		return "cr * " + price.Mul(price, scale).FloatString(places)
	}), nil
}

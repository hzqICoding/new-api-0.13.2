// Package cachepolicy defines the versioned cache-read pricing policy.
package cachepolicy

import (
	"fmt"
	"math"
	"slices"
)

type Change struct {
	Expected *int64 `json:"expected_revision"`
	Policy   Policy `json:"policy"`
}

type Policy struct {
	Version  int                `json:"version"`
	Revision int64              `json:"revision"`
	Scope    []string           `json:"scope"`
	Factors  map[string]float64 `json:"factors"`
}

func Empty() Policy { return Policy{Version: 1, Scope: []string{}, Factors: map[string]float64{}} }

func Supported(model string) bool {
	switch model {
	case "gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra":
		return true
	}
	return false
}
func (p Policy) Validate() error {
	if p.Version != 1 || p.Revision < 0 || p.Factors == nil || p.Scope == nil || len(p.Scope) > 512 {
		return fmt.Errorf("invalid cache policy")
	}
	if !slices.IsSorted(p.Scope) {
		return fmt.Errorf("unordered scope")
	}
	for i, v := range p.Scope {
		if v == "" || (i > 0 && v == p.Scope[i-1]) {
			return fmt.Errorf("invalid scope")
		}
	}
	for m, v := range p.Factors {
		if !Supported(m) || math.IsNaN(v) || math.IsInf(v, 0) || v < 0.1 || v > 10 || math.Abs(v*100-math.Round(v*100)) > 1e-8 {
			return fmt.Errorf("invalid cache multiplier")
		}
	}
	return nil
}
func (p Policy) Factor(scope, model string) float64 {
	if v, ok := p.Factors[model]; ok {
		if _, ok = slices.BinarySearch(p.Scope, scope); ok {
			return v
		}
	}
	return 1
}

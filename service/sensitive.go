package service

import (
	"errors"

	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/sensitive"
	"github.com/QuantumNous/new-api/model"
)

// Scan the segments using the policy acquired at the start of this request.
// The scanner resets on each segment; only counters cross message boundaries.
func ScanPromptSensitive(request dto.Request, matcher *sensitive.Matcher) sensitive.Result {
	var out sensitive.Result
	if matcher.RuleCount() == 0 {
		return out
	}
	visitSegments(request, promptTextVisitor{borrow: true, yield: func(text string) bool {
		hit := matcher.Scan(text)
		if hit.Blocked || hit.ExemptHits != 0 {
			hit.ExemptHits += out.ExemptHits
			out = hit
		}
		return !hit.Blocked
	}})
	return out
}

// Compatibility helpers return categories, never the matched dictionary text.
func CheckSensitiveMessages(messages []dto.Message) ([]string, error) {
	policy := model.CurrentSensitivePolicy()
	if !policy.ShouldCheckPrompt() {
		return nil, nil
	}
	if policy.State != sensitive.Ready {
		return nil, errors.New("sensitive policy unavailable")
	}
	hit := ScanPromptSensitive(&dto.GeneralOpenAIRequest{Messages: messages}, policy.Compiled)
	if hit.Blocked {
		return []string{hit.Tier}, errors.New("sensitive words detected")
	}
	return nil, nil
}

func CheckSensitiveText(text string) (bool, []string) { return SensitiveWordContains(text) }

func SensitiveWordContains(text string) (bool, []string) {
	policy := model.CurrentSensitivePolicy()
	if !policy.ShouldCheckPrompt() {
		return false, nil
	}
	if policy.State != sensitive.Ready {
		return true, []string{"unavailable"}
	}
	hit := policy.Compiled.Scan(text)
	if hit.Blocked {
		return true, []string{hit.Tier}
	}
	return false, nil
}

func SensitiveWordReplace(text string, returnImmediately bool) (bool, []string, string) {
	policy := model.CurrentSensitivePolicy()
	if !policy.ShouldCheckPrompt() {
		return false, nil, text
	}
	if policy.State != sensitive.Ready {
		return true, []string{"unavailable"}, ""
	}
	return policy.Compiled.Replace(text, returnImmediately)
}

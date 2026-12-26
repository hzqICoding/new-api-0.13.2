package sensitive

const LogTag = "[prompt_sensitive]"

type PolicyState uint8

const (
	Uninitialized PolicyState = iota
	Ready
)

type Config struct {
	CheckEnabled         bool
	CheckOnPromptEnabled bool
	RawText              string
}

// Snapshot is copied at admission. Compiled is shared and immutable once built.
type Snapshot struct {
	Config
	Version  uint64
	State    PolicyState
	Compiled *Matcher
}

func (s Snapshot) ShouldCheckPrompt() bool { return s.CheckEnabled && s.CheckOnPromptEnabled }

// Prepare never changes a published snapshot. Switch-only updates reuse its trie.
func (s Snapshot) Prepare(next Config) (Snapshot, error) {
	if s.State == Ready && s.Config == next {
		return s, nil
	}
	m := s.Compiled
	if s.State != Ready || s.RawText != next.RawText {
		var err error
		m, err = Compile(next.RawText)
		if err != nil {
			return s, err
		}
	}
	return Snapshot{Config: next, Version: s.Version + 1, State: Ready, Compiled: m}, nil
}

package auth

import (
	"crypto/rand"
	_ "embed"
	"fmt"
	"math/big"
	"strings"
	"sync"
)

const (
	// DefaultDicewareWords produces ~51.7 bits of entropy using EFF Short Wordlist #1 (1,296 words).
	DefaultDicewareWords = 5
	// MinDicewareWords enforces a minimum of 4 words (~41.4 bits of entropy, always >= 15 chars).
	MinDicewareWords = 4
	// MaxDicewareWords keeps generated passphrases well within MaxPasswordLength.
	MaxDicewareWords = 12
)

//go:embed eff_short_wordlist.txt
var effShortWordlistRaw string

var (
	dicewareOnce  sync.Once
	dicewareWords []string
)

func loadDicewareWords() []string {
	dicewareOnce.Do(func() {
		for _, line := range strings.Split(effShortWordlistRaw, "\n") {
			w := strings.TrimSpace(line)
			if w == "" || strings.HasPrefix(w, "#") {
				continue
			}
			dicewareWords = append(dicewareWords, w)
		}
	})
	return dicewareWords
}

// GenerateDiceware generates a typeable, hyphen-separated Diceware passphrase using crypto/rand
// and the embedded EFF Short Wordlist #1 (1,296 short words, 3-5 letters each).
func GenerateDiceware(wordCount int) (string, error) {
	if wordCount == 0 {
		wordCount = DefaultDicewareWords
	}
	if wordCount < MinDicewareWords || wordCount > MaxDicewareWords {
		return "", fmt.Errorf("diceware word count must be between %d and %d", MinDicewareWords, MaxDicewareWords)
	}
	words := loadDicewareWords()
	if len(words) < 1000 {
		return "", fmt.Errorf("embedded diceware wordlist is incomplete (%d words)", len(words))
	}

	maxIdx := big.NewInt(int64(len(words)))
	picked := make([]string, wordCount)
	for i := range picked {
		n, err := rand.Int(rand.Reader, maxIdx)
		if err != nil {
			return "", fmt.Errorf("generate diceware word: %w", err)
		}
		picked[i] = words[n.Int64()]
	}
	return strings.Join(picked, "-"), nil
}

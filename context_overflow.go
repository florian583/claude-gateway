package main

import (
	"bytes"
	"regexp"
	"strconv"
)

var promptTooLongPattern = regexp.MustCompile(`prompt is too long: (\d+) tokens`)

// overflowPromptTokens reads the prompt size from a context-limit rejection.
func overflowPromptTokens(body []byte) int {
	match := promptTooLongPattern.FindSubmatch(bytes.ToLower(body))
	if match == nil {
		return 0
	}
	tokens, _ := strconv.Atoi(string(match[1]))
	return tokens
}

func laterAttemptFits(attempts []claudeCandidateAttempt, tokens int) bool {
	for _, attempt := range attempts {
		if attempt.model.ContextWindow > tokens {
			return true
		}
	}
	return false
}

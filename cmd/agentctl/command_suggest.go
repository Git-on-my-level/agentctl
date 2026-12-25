package main

import "strings"

// ponytail: this list mirrors the public switch in run. A new command that is
// not added here is still reachable; it only loses typo suggestions.
var userCommands = []string{
	"admission", "anx", "attach", "await", "await-any", "bootstrap", "cancel",
	"capabilities", "children", "config", "context", "continue", "data", "delegate",
	"dispatch", "doctor", "events", "examples", "fanout", "help", "id", "identity",
	"inbox", "knowledge", "orient", "portable", "promote", "recent", "reconcile", "result",
	"route", "run", "schema", "skills", "status", "steer", "subscribe", "supervisor",
	"update", "version", "workspace",
}

func suggestCommand(name string) (string, bool) { return closestName(name, userCommands) }

// closestName accepts one unambiguous candidate within two edits.
func closestName(name string, candidates []string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}
	for _, cmd := range candidates {
		if strings.EqualFold(name, cmd) {
			return cmd, true
		}
	}
	best, second := 1<<30, 1<<30
	match := ""
	for _, cmd := range candidates {
		distance := editDistance(name, cmd)
		if distance < best {
			second = best
			best = distance
			match = cmd
		} else if distance < second {
			second = distance
		}
	}
	if match == "" || best > 2 || best >= second {
		return "", false
	}
	return match, true
}

func editDistance(left, right string) int {
	a, b := []rune(left), []rune(right)
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 0
			if a[i-1] != b[j-1] {
				cost = 1
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

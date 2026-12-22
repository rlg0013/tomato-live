package main

import (
	"math"
	"strings"
	"unicode"
)

// A two-class multinomial naive Bayes router. Only the tool choice is
// learned. Neither the question nor the model supplies order facts or IDs.
type intentModel struct {
	counts map[string][2]int
	totals [2]int
}

func terms(s string) []string {
	words := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) })
	keep := words[:0]
	for _, w := range words {
		switch w {
		case "the", "is", "it", "my", "order", "a", "an", "i", "am", "has", "this", "for", "what", "of", "delivery", "food", "rider", "please", "so", "to", "on", "s", "t":
			continue
		}
		keep = append(keep, w)
	}
	return keep
}

func train(examples [2][]string) intentModel {
	m := intentModel{counts: make(map[string][2]int)}
	for i, rows := range examples {
		for _, row := range rows {
			for _, word := range terms(row) {
				n := m.counts[word]
				n[i]++
				m.counts[word] = n
				m.totals[i]++
			}
		}
	}
	return m
}

var router = train([2][]string{
	{"where is the rider", "track my delivery", "show order status", "when will my food arrive",
		"where is my food now", "what is the eta", "arrival time please", "has the restaurant accepted",
		"is it ready for pickup", "is my order on the way", "how far away is my driver", "locate my order", "where is my order"},
	{"why is it delayed", "why so late", "why am I waiting", "what caused the delay",
		"the order is late", "why hasn't it arrived", "what is taking so long", "is the rider stuck",
		"food still not here", "reason for this delay", "running behind schedule", "late again", "what went wrong"},
})

func (m intentModel) classify(q string) string {
	var score float64
	for _, w := range terms(q) {
		n, ok := m.counts[w]
		if !ok {
			continue
		}
		score += math.Log(float64(n[1]+1)/float64(m.totals[1]+len(m.counts))) -
			math.Log(float64(n[0]+1)/float64(m.totals[0]+len(m.counts)))
	}
	if score > 0.25 {
		return "delay"
	}
	if score < -0.25 {
		return "status"
	}
	return "fallback"
}

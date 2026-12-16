package app

import (
	"fmt"
	"strings"
)

type inputDetails struct {
	Cached int `json:"cached_tokens"`
}

// Usage values come from provider responses; never infer billing from text length.
type tokenUsage struct {
	Input           int          `json:"prompt_tokens"`
	Output          int          `json:"completion_tokens"`
	InputResponses  int          `json:"input_tokens"`
	OutputResponses int          `json:"output_tokens"`
	PromptDetails   inputDetails `json:"prompt_tokens_details"`
	InputDetails    inputDetails `json:"input_tokens_details"`
	Cost            *float64     `json:"cost"`
}

func (u tokenUsage) counts() (int, int) {
	if u.InputResponses != 0 || u.OutputResponses != 0 {
		return u.InputResponses, u.OutputResponses
	}
	return u.Input, u.Output
}

// Stream chunks are cumulative snapshots. Some providers send the prompt,
// completion and price in separate chunks, others repeat the full usage.
func (u *tokenUsage) mergeSnapshot(next tokenUsage) {
	in, out := next.counts()
	if in > 0 {
		u.Input = in
	}
	if out > 0 {
		u.Output = out
	}
	if next.PromptDetails.Cached > 0 {
		u.PromptDetails = next.PromptDetails
	}
	if next.InputDetails.Cached > 0 {
		u.InputDetails = next.InputDetails
	}
	if next.Cost != nil {
		u.Cost = next.Cost
	}
}

type usageEvent struct {
	Model string
	Usage tokenUsage
	Child bool
}

type sessionUsage struct {
	Input     int     `json:"input"`
	Output    int     `json:"output"`
	LastInput int     `json:"last_input"`
	LastModel string  `json:"last_model,omitempty"`
	Cost      float64 `json:"cost"`
	Priced    bool    `json:"priced"`
	Unpriced  bool    `json:"unpriced"`
	Known     bool    `json:"known"`
	Missing   bool    `json:"missing"`
}

func loadSessionUsage(name string) sessionUsage {
	if name == "" {
		return sessionUsage{}
	}
	archive, err := readMemoryArchive(name)
	if err != nil {
		return sessionUsage{}
	}
	return archive.Usage
}

func (u *sessionUsage) add(event usageEvent, cfg config) {
	in, out := event.Usage.counts()
	missing := in == 0 && out == 0
	if missing {
		u.Missing = true
		if !event.Child {
			u.LastModel = ""
		}
	} else {
		u.Input += in
		u.Output += out
		if !event.Child {
			u.LastInput = in
			u.LastModel = event.Model
		}
		u.Known = true
	}
	if cost := event.Usage.Cost; cost != nil && *cost >= 0 {
		u.Priced = true
		u.Cost += *cost
		return
	}
	model := cfg.SelectedModel()
	if missing || event.Model != cfg.ModelReference() || (!model.Cost.Configured && model.Cost.Input == 0 && model.Cost.Output == 0) {
		u.Unpriced = true
		return
	}
	u.Priced = true
	amount := float64(in)*model.Cost.Input + float64(out)*model.Cost.Output
	if rate := model.Cost.CachedInput; rate != nil {
		cached := min(in, max(0, max(event.Usage.PromptDetails.Cached, event.Usage.InputDetails.Cached)))
		amount += float64(cached) * (*rate - model.Cost.Input)
	}
	u.Cost += amount / 1e6
}

func (u sessionUsage) metrics(cfg config) []string {
	window := "context: ?"
	if size := cfg.SelectedModel().ContextWindow; size > 0 {
		if u.LastModel != "" && u.LastModel == cfg.ModelReference() {
			window = fmt.Sprintf("context: %d/%d (%.1f%%)", u.LastInput, size, 100*float64(u.LastInput)/float64(size))
		} else {
			window = fmt.Sprintf("context: ?/%d", size)
		}
	} else if u.LastModel != "" && u.LastModel == cfg.ModelReference() {
		window = fmt.Sprintf("context: %d/?", u.LastInput)
	}
	tokens := "session: ? tokens"
	if u.Known {
		tokens = fmt.Sprintf("session: %d in + %d out tokens", u.Input, u.Output)
		if u.Missing {
			tokens += " (partial)"
		}
	}
	cost := "cost: ?"
	if u.Priced {
		value := fmt.Sprintf("$%.4f", u.Cost)
		if u.Cost > 0 && u.Cost < .0001 {
			value = "$" + strings.TrimRight(fmt.Sprintf("%.9f", u.Cost), "0")
			if value == "$0." {
				value = "<$0.000000001"
			}
		}
		if u.Unpriced {
			cost += " (" + value + " partial)"
		} else {
			cost = "cost: " + value
		}
	}
	return []string{window, tokens, cost}
}

func (u sessionUsage) summary(cfg config) string {
	return strings.Join(u.metrics(cfg), " · ")
}

func (cfg config) recordUsage(usage tokenUsage) {
	if cfg.OnUsage != nil {
		cfg.OnUsage(usageEvent{Model: cfg.ModelReference(), Usage: usage, Child: cfg.Subagent})
	}
}

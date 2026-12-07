package main

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"unicode"
)

const (
	workflowTextLimit = 1024
	workflowMinSet    = 4
	workflowMaxSet    = 32
)

type learnedStep struct {
	Operation string `json:"operation"`
	Argument  string `json:"argument,omitempty"`
}

type workflowExample struct {
	Sequence int64
	Input    string
	Expected string
}

var errWorkflowInput = errors.New("input is outside the workflow's supported format or size")

func validWorkflowText(text string) bool {
	return len(text) <= workflowTextLimit && !strings.ContainsRune(text, '\x00')
}

func runLearnedWorkflow(steps []learnedStep, input string) (string, error) {
	if len(steps) > 2 || !validWorkflowText(input) {
		return "", errWorkflowInput
	}
	for _, step := range steps {
		if step.Argument != "" && step.Operation != "json_field" && step.Operation != "csv_column" {
			return "", errWorkflowInput
		}
		switch step.Operation {
		case "trim":
			input = strings.TrimSpace(input)
		case "lowercase":
			input = strings.ToLower(input)
		case "uppercase":
			input = strings.ToUpper(input)
		case "collapse_space":
			input = strings.Join(strings.Fields(input), " ")
		case "slug":
			input = strings.Join(strings.FieldsFunc(strings.ToLower(input), func(r rune) bool {
				return !unicode.IsLetter(r) && !unicode.IsDigit(r)
			}), "-")
		case "json_compact":
			if !json.Valid([]byte(input)) {
				return "", errWorkflowInput
			}
			var value json.RawMessage = []byte(input)
			encoded, err := json.Marshal(value)
			if err != nil {
				return "", errWorkflowInput
			}
			input = string(encoded)
		case "json_field":
			var object map[string]json.RawMessage
			if !learnedWorkflowName.MatchString(step.Argument) || json.Unmarshal([]byte(input), &object) != nil {
				return "", errWorkflowInput
			}
			field, ok := object[step.Argument]
			if !ok || json.Unmarshal(field, &input) != nil || string(field) == "null" {
				return "", errWorkflowInput
			}
		case "csv_column":
			if len(step.Argument) != 1 || step.Argument[0] < '0' || step.Argument[0] > '4' {
				return "", errWorkflowInput
			}
			column := int(step.Argument[0] - '0')
			reader := csv.NewReader(strings.NewReader(input))
			fields, err := reader.Read()
			if err != nil || column >= len(fields) {
				return "", errWorkflowInput
			}
			if _, err := reader.Read(); !errors.Is(err, io.EOF) {
				return "", errWorkflowInput
			}
			input = fields[column]
		default:
			return "", errWorkflowInput
		}
		if !validWorkflowText(input) {
			return "", errWorkflowInput
		}
	}
	return input, nil
}

func workflowMatches(steps []learnedStep, example workflowExample) bool {
	actual, err := runLearnedWorkflow(steps, example.Input)
	return err == nil && actual == example.Expected
}

func workflowScore(steps []learnedStep, examples []workflowExample) int {
	matches := 0
	for _, example := range examples {
		if workflowMatches(steps, example) {
			matches++
		}
	}
	return matches
}

// Fit exactly one challenger using training examples. The independent replay
// set is never used to choose operators, parameters or a tie-break winner.
func fitLearnedWorkflow(training []workflowExample) []learnedStep {
	if len(training) < workflowMinSet || workflowScore(nil, training) == len(training) {
		return nil
	}
	steps := []learnedStep{
		{Operation: "trim"}, {Operation: "collapse_space"}, {Operation: "lowercase"},
		{Operation: "uppercase"}, {Operation: "slug"}, {Operation: "json_compact"},
	}
	for i := byte('0'); i <= '4'; i++ {
		steps = append(steps, learnedStep{Operation: "csv_column", Argument: string(i)})
	}
	// Accept field names from training input only. The allowlist and count cap
	// keep candidate enumeration bounded and fields out of generated prompts.
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(training[0].Input), &object) == nil {
		keys := make([]string, 0, len(object))
		for key := range object {
			if learnedWorkflowName.MatchString(key) {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys[:min(len(keys), 8)] {
			steps = append(steps, learnedStep{Operation: "json_field", Argument: key})
		}
	}
	for _, step := range steps {
		candidate := []learnedStep{step}
		if workflowScore(candidate, training) == len(training) {
			return candidate
		}
	}
	for _, first := range steps {
		for _, second := range steps {
			if first == second {
				continue
			}
			candidate := []learnedStep{first, second}
			if workflowScore(candidate, training) == len(training) {
				return candidate
			}
		}
	}
	return nil
}

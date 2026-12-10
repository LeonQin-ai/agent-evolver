// Package workflow evaluates and fits bounded text transformations.
package workflow

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const (
	workflowTextLimit = 1024
	// MinExamples is the minimum size of a training or evaluation set.
	MinExamples = 4
	// MaxExamples is the maximum number of examples loaded for a set.
	MaxExamples = 32
)

// Step applies one allowlisted text transformation.
type Step struct {
	Operation string `json:"operation"`
	Argument  string `json:"argument,omitempty"`
}

// Example pairs input with the expected output.
type Example struct {
	Sequence int64
	Input    string
	Expected string
}

// ErrInput indicates an unsupported operation or input.
var ErrInput = errors.New("input is outside the workflow's supported format or size")

var workflowName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,47}$`)

// ValidName reports whether a workflow or JSON field name uses the permitted syntax.
func ValidName(name string) bool {
	return workflowName.MatchString(name)
}

// ValidText reports whether text fits the workflow input and output limits.
func ValidText(text string) bool {
	return len(text) <= workflowTextLimit && !strings.ContainsRune(text, '\x00')
}

// Apply evaluates steps in order.
func Apply(steps []Step, input string) (string, error) {
	if len(steps) > 2 || !ValidText(input) {
		return "", ErrInput
	}
	for _, step := range steps {
		if step.Argument != "" && step.Operation != "json_field" && step.Operation != "csv_column" {
			return "", ErrInput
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
				return "", ErrInput
			}
			var value json.RawMessage = []byte(input)
			encoded, err := json.Marshal(value)
			if err != nil {
				return "", ErrInput
			}
			input = string(encoded)
		case "json_field":
			var object map[string]json.RawMessage
			if !ValidName(step.Argument) || json.Unmarshal([]byte(input), &object) != nil {
				return "", ErrInput
			}
			field, ok := object[step.Argument]
			if !ok || json.Unmarshal(field, &input) != nil || string(field) == "null" {
				return "", ErrInput
			}
		case "csv_column":
			if len(step.Argument) != 1 || step.Argument[0] < '0' || step.Argument[0] > '4' {
				return "", ErrInput
			}
			column := int(step.Argument[0] - '0')
			reader := csv.NewReader(strings.NewReader(input))
			fields, err := reader.Read()
			if err != nil || column >= len(fields) {
				return "", ErrInput
			}
			if _, err := reader.Read(); !errors.Is(err, io.EOF) {
				return "", ErrInput
			}
			input = fields[column]
		default:
			return "", ErrInput
		}
		if !ValidText(input) {
			return "", ErrInput
		}
	}
	return input, nil
}

func matches(steps []Step, example Example) bool {
	actual, err := Apply(steps, example.Input)
	return err == nil && actual == example.Expected
}

// Score counts examples whose expected output is produced by the steps.
func Score(steps []Step, examples []Example) int {
	count := 0
	for _, example := range examples {
		if matches(steps, example) {
			count++
		}
	}
	return count
}

// Fit exactly one challenger using training examples. The independent replay
// set is never used to choose operators, parameters or a tie-break winner.
func Fit(training []Example) []Step {
	if len(training) < MinExamples || Score(nil, training) == len(training) {
		return nil
	}
	steps := []Step{
		{Operation: "trim"}, {Operation: "collapse_space"}, {Operation: "lowercase"},
		{Operation: "uppercase"}, {Operation: "slug"}, {Operation: "json_compact"},
	}
	for i := byte('0'); i <= '4'; i++ {
		steps = append(steps, Step{Operation: "csv_column", Argument: string(i)})
	}
	// Accept field names from training input only. The allowlist and count cap
	// keep candidate enumeration bounded and fields out of generated prompts.
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(training[0].Input), &object) == nil {
		keys := make([]string, 0, len(object))
		for key := range object {
			if ValidName(key) {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys[:min(len(keys), 8)] {
			steps = append(steps, Step{Operation: "json_field", Argument: key})
		}
	}
	for _, step := range steps {
		candidate := []Step{step}
		if Score(candidate, training) == len(training) {
			return candidate
		}
	}
	for _, first := range steps {
		for _, second := range steps {
			if first == second {
				continue
			}
			candidate := []Step{first, second}
			if Score(candidate, training) == len(training) {
				return candidate
			}
		}
	}
	return nil
}

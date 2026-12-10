package workflow

import (
	"strings"
	"testing"
)

func TestLearnedWorkflowLimits(t *testing.T) {
	for _, scenario := range []struct {
		steps []Step
		input string
	}{
		{[]Step{{Operation: "shell"}}, "hello"},
		{[]Step{{Operation: "trim", Argument: "unexpected"}}, "hello"},
		{[]Step{{Operation: "trim"}, {Operation: "slug"}, {Operation: "uppercase"}}, "hello"},
		{[]Step{{Operation: "json_field", Argument: "value"}}, `{"value":null}`},
		{[]Step{{Operation: "json_field", Argument: "value"}}, `{"value":7}`},
		{[]Step{{Operation: "csv_column", Argument: "2"}}, "a,b"},
		{[]Step{{Operation: "csv_column", Argument: "0"}}, "a,b\nc,d"},
		{[]Step{{Operation: "trim"}}, strings.Repeat("界", 400)},
	} {
		if _, err := Apply(scenario.steps, scenario.input); err == nil {
			t.Errorf("unexpectedly accepted steps %+v and input %q", scenario.steps, scenario.input)
		}
	}
}

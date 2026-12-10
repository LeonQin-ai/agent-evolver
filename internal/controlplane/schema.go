package controlplane

import _ "embed"

//go:embed schema/core.sql
var coreSchema string

//go:embed schema/learned_workflow.sql
var learnedWorkflowSchema string

var schema = coreSchema + "\n" + learnedWorkflowSchema

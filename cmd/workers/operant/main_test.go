package main

import (
	"testing"

	"go.temporal.io/sdk/testsuite"
)

// Register renders each Charter's templates over a filled Charter, so a template
// mistake fails here rather than at the worker's start.
func TestRegister(t *testing.T) {
	var s testsuite.WorkflowTestSuite
	register(s.NewTestWorkflowEnvironment())
}

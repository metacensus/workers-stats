package main

import (
	"testing"

	"go.temporal.io/sdk/testsuite"
)

// register panics on a template mistake; the test fails on the panic.
func TestRegister(t *testing.T) {
	var s testsuite.WorkflowTestSuite
	register(s.NewTestWorkflowEnvironment())
}

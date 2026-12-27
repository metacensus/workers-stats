// Package record is what TestRecord shares between packages: a dev server
// whose orchestrator and sandbox workflows are placeholders this package
// signals for, a sandbox that is a directory, and the waits and writes that
// record a history as the replayer reads it. ID alone builds without the
// integration tag, for TestReplay.
package record

// ID is the workflow id the replayer runs every history as, and so the id
// each is recorded under: a session names its answerer from it.
const ID = "ReplayId"

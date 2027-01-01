package stager

import (
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	statsv1 "github.com/metacensus/workers-stats/gen/stats/v1"
)

// storeTimeout bounds one write to the store.
const storeTimeout = 10 * time.Minute

// MarshalCorpus is a corpus as the indented JSON document the store holds at
// CorpusFile.
func MarshalCorpus(c *statsv1.ProjectCorpus) ([]byte, error) {
	return protojson.MarshalOptions{Multiline: true}.Marshal(c)
}

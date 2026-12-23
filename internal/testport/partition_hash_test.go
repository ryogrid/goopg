package testport

import (
	_ "embed"
	"testing"
)

//go:embed testdata/partition_hash.sql
var partitionHashScript string

// TestPort_PartitionHashOfEveryType compares the partition each value of each
// type goes to; satisfies_hash_partition shows six more bits of the hash.
func TestPort_PartitionHashOfEveryType(t *testing.T) {
	sameAsPG(t, partitionHashScript, "--encoding=UTF8", "--locale=C")
}

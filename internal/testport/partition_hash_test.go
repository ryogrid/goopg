package testport

import (
	_ "embed"
	"testing"
)

//go:embed testdata/partition_hash.sql
var partitionHashScript string

//go:embed testdata/partition_dml.sql
var partitionDMLScript string

// TestPort_PartitionHashOfEveryType compares the partition each value of each
// type goes to; satisfies_hash_partition shows six more bits of the hash.
func TestPort_PartitionHashOfEveryType(t *testing.T) {
	sameAsPG(t, partitionHashScript, "--encoding=UTF8", "--locale=C")
}

// TestPort_PartitionDML: every statement that stores a row routes it, or checks
// the constraint of the partition it names.
func TestPort_PartitionDML(t *testing.T) {
	sameAsPG(t, partitionDMLScript)
}

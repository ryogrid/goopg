package testport

import "testing"

// These compare scripts of COPY and of partitions with the output of PostgreSQL.

func TestPort_PartitionCopy(t *testing.T) { runCompareScript(t, "partition_copy") }

func TestPort_PartitionErrors(t *testing.T) { runCompareScript(t, "partition_errors") }

func TestPort_PartitionLevels(t *testing.T) { runCompareScript(t, "partition_levels") }

package outcome_test

import (
	"os"
	"testing"

	"github.com/rezzminator/callmeter/internal/testjail"
)

// TestMain gives this package a TMPDIR and environment of its own.
func TestMain(m *testing.M) { os.Exit(testjail.Run(m)) }

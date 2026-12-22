package command

import (
	"os"
	"testing"

	"github.com/rezzminator/callmeter/internal/testjail"
)

func TestMain(m *testing.M) {
	tempRoots = nil // never the host's own temp directories
	os.Exit(testjail.Run(m))
}

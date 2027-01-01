package repositories

import (
	"os"
	"testing"

	"github.com/protengplus/proteng-conductor/internal/logger"
)

// TestMain builds the logger the repositories write their errors to, which is
// nil until InitZap runs
func TestMain(m *testing.M) {
	logger.InitZap()
	os.Exit(m.Run())
}

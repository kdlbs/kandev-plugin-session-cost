package pkgtar

import (
	"os"
	"testing"
)

func TestSessionCostReleaseInstall(t *testing.T) {
	archive, err := os.Open(os.Getenv("SESSION_COST_ARCHIVE"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	if _, err := Install(archive, t.TempDir()); err != nil {
		t.Fatalf("full package failed minimum-host installation: %v", err)
	}
}

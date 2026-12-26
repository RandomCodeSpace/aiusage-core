package hermes

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/RandomCodeSpace/aiusage-core/adapter"
	"github.com/RandomCodeSpace/aiusage-core/model"
)

// TestWriter111ReasoningInsideOutput is not live evidence of reasoning. Hermes
// 1.1.1 wrote this database from a stub server that reported prompt 1000
// (cached 600), completion 500 (reasoning 120) and total 1500. The writer
// stores 500 as output, so reasoning is a part of output.
func TestWriter111ReasoningInsideOutput(t *testing.T) {
	body, err := os.ReadFile("testdata/writer-1.1.1-reasoning.sql")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(body)) != "0bd2a33f81b1087071dcde93bb822fe2d350a189ad9bf05c12bc0c398e36c521" {
		t.Fatal("fixture hash changed")
	}
	path := filepath.Join(t.TempDir(), dbName)
	execDB(t, path, string(body))
	obs, err := (Adapter{}).Collect(context.Background(), adapter.Source{Tool: model.ToolHermes, Path: path})
	if err != nil || len(obs.Snapshots) != 1 {
		t.Fatalf("observation = %+v, %v", obs, err)
	}
	s := obs.Snapshots[0]
	if s.Key != "local-7ee56a0888f106992043a39df2b33f2566afc8a37a9c269a43317667b7570eea" || s.Model != "stub-reasoner" || s.Provider != "custom" ||
		s.InputTokens != 400 || s.OutputTokens != 500 || s.CacheReadTokens != 600 || s.CacheCreationTokens != 0 || s.ReasoningTokens != 120 || s.TotalTokens != 1500 {
		t.Fatalf("snapshot = %+v", s)
	}
	if got := model.ReasoningReportFor(model.ToolHermes); got != model.ReasoningReportSubset {
		t.Fatalf("reasoning report = %q", got)
	}
}

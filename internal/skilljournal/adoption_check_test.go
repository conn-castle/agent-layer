package skilljournal_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/conn-castle/agent-layer/internal/config"
	"github.com/conn-castle/agent-layer/internal/skilljournal"
	"github.com/conn-castle/agent-layer/internal/skillmigration"
	"github.com/conn-castle/agent-layer/internal/testutil"
)

func TestAdoptionEvidencePreflightsBothTiersBeforeRecovery(t *testing.T) {
	for _, kind := range []string{"v2", "retirements", "backup", "backup with unsafe journal"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			paths := config.DefaultPaths(root)
			skills := filepath.Join(root, ".agent-layer/skills-imported/.staging")
			instructions := filepath.Join(root, ".agent-layer/instructions-imported/.staging")
			writeRecoveryEvidence(t, filepath.Join(skills, skilljournal.FileName), `{"version":1,"committed":true}`)
			switch kind {
			case "v2":
				writeRecoveryEvidence(t, filepath.Join(instructions, skilljournal.FileName), `{"version":2}`)
			case "retirements":
				writeRecoveryEvidence(t, filepath.Join(instructions, skilljournal.FileName), `{"version":1,"local_retirements":["rules.md"]}`)
			case "backup", "backup with unsafe journal":
				writeRecoveryEvidence(t, filepath.Join(instructions, "local-rules.md"), "only surviving content")
				if kind == "backup with unsafe journal" {
					require.NoError(t, os.Mkdir(filepath.Join(instructions, skilljournal.FileName), 0o750))
				}
			}
			before := testutil.SnapshotEvidence(t, root)
			require.ErrorIs(t, skillmigration.RecoverBoth(paths), skilljournal.ErrAdoptionJournal)
			require.Equal(t, before, testutil.SnapshotEvidence(t, root))
			require.ErrorIs(t, skilljournal.Recover(paths.InstructionTargets()), skilljournal.ErrAdoptionJournal)
			require.Equal(t, before, testutil.SnapshotEvidence(t, root))
			require.NoError(t, os.RemoveAll(instructions))
			require.NoError(t, skillmigration.RecoverBoth(paths))
			require.NoDirExists(t, skills)
		})
	}
}

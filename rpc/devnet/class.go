package devnet

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/NethermindEth/juno/starknet"
	"github.com/stretchr/testify/require"
)

// GenesisAccountClass reads the Sierra fixture for the devnet account class.
func GenesisAccountClass(t testing.TB) *starknet.SierraClass {
	t.Helper()
	root, err := repoRoot()
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(root, "genesis", "classes", "account.json"))
	require.NoError(t, err)
	var class starknet.SierraClass
	require.NoError(t, json.Unmarshal(data, &class))
	return &class
}

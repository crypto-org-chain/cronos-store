package client

import (
	"path/filepath"
	"testing"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/suite"
)

type VersionRangeFlagsSuite struct {
	suite.Suite
}

func TestVersionRangeFlagsSuite(t *testing.T) {
	suite.Run(t, new(VersionRangeFlagsSuite))
}

func (s *VersionRangeFlagsSuite) TestNegativeVersionRangeRejected() {
	opts := Options{
		DefaultStores: []string{testStoreKey},
		OpenReadOnlyDB: func(string, dbm.BackendType) (dbm.DB, error) {
			s.FailNow("db must not be opened for an invalid range")
			return nil, nil
		},
	}
	commands := []struct {
		name          string
		newCmd        func() *cobra.Command
		args          func(outDir string) []string
		createsOutDir bool
	}{
		{"dump", func() *cobra.Command { return DumpChangeSetCmd(opts) }, func(outDir string) []string { return []string{outDir} }, true},
		{"dump-memiavl", func() *cobra.Command { return DumpMemiavlChangeSetCmd(opts) }, func(outDir string) []string { return []string{outDir} }, true},
		{"dump-versiondb", func() *cobra.Command { return DumpVersionDBChangeSetCmd(opts.DefaultStores) }, func(outDir string) []string {
			return []string{filepath.Join(filepath.Dir(outDir), "versiondb"), outDir}
		}, true},
		{"print", PrintChangeSetCmd, func(outDir string) []string { return []string{filepath.Join(outDir, "changeset")} }, false},
	}
	testCases := []struct {
		name      string
		args      []string
		expErrMsg string
	}{
		{"negative start version", []string{"--" + flagStartVersion, "-1"}, "invalid start version: -1"},
		{"negative end version", []string{"--" + flagEndVersion, "-1"}, "invalid end version: -1"},
	}

	for _, command := range commands {
		for _, tc := range testCases {
			s.Run(command.name+"/"+tc.name, func() {
				outDir := filepath.Join(s.T().TempDir(), "out")

				cmd := command.newCmd()
				cmd.SetArgs(append(command.args(outDir), tc.args...))
				s.Require().ErrorContains(cmd.Execute(), tc.expErrMsg)
				if command.createsOutDir {
					s.Require().NoDirExists(outDir)
				}
			})
		}
	}
}

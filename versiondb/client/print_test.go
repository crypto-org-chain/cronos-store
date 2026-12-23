package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/cosmos/iavl"
	"github.com/stretchr/testify/suite"
)

type PrintChangeSetCmdSuite struct {
	suite.Suite
}

func TestPrintChangeSetCmdSuite(t *testing.T) {
	suite.Run(t, new(PrintChangeSetCmdSuite))
}

func (s *PrintChangeSetCmdSuite) TestVersionRange() {
	versions := []int64{1, 2, 3, 4}
	pairAt := func(version int64) *iavl.KVPair {
		return &iavl.KVPair{Key: []byte("key"), Value: []byte(fmt.Sprintf("value-%d", version))}
	}

	file := filepath.Join(s.T().TempDir(), "changeset")
	fp, err := os.Create(file)
	s.Require().NoError(err)
	for _, version := range versions {
		s.Require().NoError(WriteChangeSet(fp, version, &iavl.ChangeSet{Pairs: []*iavl.KVPair{pairAt(version)}}))
	}
	s.Require().NoError(fp.Close())

	testCases := []struct {
		name        string
		args        []string
		expVersions []int64
		noParse     bool
	}{
		{name: "all versions by default", expVersions: versions},
		{
			name:        "start version is inclusive",
			args:        []string{"--" + flagStartVersion, "2"},
			expVersions: []int64{2, 3, 4},
		},
		{
			name:        "end version is exclusive",
			args:        []string{"--" + flagEndVersion, "3"},
			expVersions: []int64{1, 2},
		},
		{
			name:        "start and end version",
			args:        []string{"--" + flagStartVersion, "2", "--" + flagEndVersion, "4"},
			expVersions: []int64{2, 3},
		},
		{
			name:        "start beyond the last version",
			args:        []string{"--" + flagStartVersion, "5"},
			expVersions: nil,
		},
		{
			name:        "version numbers only",
			args:        []string{"--" + flagNoParseChangeset, "--" + flagStartVersion, "2", "--" + flagEndVersion, "4"},
			expVersions: []int64{2, 3},
			noParse:     true,
		},
		{
			name:        "version numbers only, all versions by default",
			args:        []string{"--" + flagNoParseChangeset},
			expVersions: versions,
			noParse:     true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			var expOut bytes.Buffer
			for _, version := range tc.expVersions {
				fmt.Fprintf(&expOut, "version: %d\n", version)
				if !tc.noParse {
					js, err := json.Marshal(pairAt(version))
					s.Require().NoError(err)
					fmt.Fprintln(&expOut, string(js))
				}
			}

			var out bytes.Buffer
			cmd := PrintChangeSetCmd()
			cmd.SetOut(&out)
			cmd.SetArgs(append([]string{file}, tc.args...))
			s.Require().NoError(cmd.Execute())
			s.Require().Equal(expOut.String(), out.String())
		})
	}
}

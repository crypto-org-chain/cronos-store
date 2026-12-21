package client

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/suite"
)

type VersionRangeFlagsSuite struct {
	suite.Suite
}

func TestVersionRangeFlagsSuite(t *testing.T) {
	suite.Run(t, new(VersionRangeFlagsSuite))
}

func (s *VersionRangeFlagsSuite) TestGetVersionRange() {
	testCases := []struct {
		name     string
		args     []string
		expStart int64
		expEnd   int64
	}{
		{name: "defaults leave end unset"},
		{name: "start only", args: []string{"--" + flagStartVersion, "3"}, expStart: 3},
		{name: "start and end", args: []string{"--" + flagStartVersion, "3", "--" + flagEndVersion, "5"}, expStart: 3, expEnd: 5},
		// each command decides what a negative version means
		{name: "negative versions pass through", args: []string{"--" + flagStartVersion, "-1", "--" + flagEndVersion, "-2"}, expStart: -1, expEnd: -2},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			cmd := &cobra.Command{}
			addVersionRangeFlags(cmd, "", "")
			s.Require().NoError(cmd.ParseFlags(tc.args))

			start, end, err := getVersionRange(cmd)
			s.Require().NoError(err)
			s.Require().Equal(tc.expStart, start)
			s.Require().Equal(tc.expEnd, end)
		})
	}
}

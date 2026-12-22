package client

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/suite"
)

type FlagsSuite struct {
	suite.Suite
}

func TestFlagsSuite(t *testing.T) {
	suite.Run(t, new(FlagsSuite))
}

func (s *FlagsSuite) TestParseVersionRange() {
	testCases := []struct {
		name      string
		args      []string
		exp       Range
		expErrMsg string
	}{
		{name: "defaults leave the range open"},
		{name: "start and end", args: []string{"--" + flagStartVersion, "3", "--" + flagEndVersion, "5"}, exp: Range{Start: 3, End: 5}},
		{name: "negative start", args: []string{"--" + flagStartVersion, "-1"}, expErrMsg: "invalid start version: -1"},
		{name: "negative end", args: []string{"--" + flagEndVersion, "-2"}, expErrMsg: "invalid end version: -2"},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			cmd := &cobra.Command{}
			addVersionRangeFlags(cmd, "", "")
			s.Require().NoError(cmd.ParseFlags(tc.args))

			versions, err := parseVersionRange(cmd)
			if tc.expErrMsg != "" {
				s.Require().EqualError(err, tc.expErrMsg)
				return
			}
			s.Require().NoError(err)
			s.Require().Equal(tc.exp, versions)
		})
	}
}

func (s *FlagsSuite) TestResolve() {
	errLatest := errors.New("latest failed")
	testCases := []struct {
		name      string
		versions  Range
		latest    func() (int64, error)
		exp       Range
		expOutput string
		expErr    error
	}{
		{
			name:      "open end defaults to latest + 1",
			versions:  Range{Start: 2},
			latest:    func() (int64, error) { return 4, nil },
			exp:       Range{Start: 2, End: 5},
			expOutput: "end version not specified, default to latest version + 1, 5\n",
		},
		{
			name:     "explicit end skips latest",
			versions: Range{Start: 2, End: 3},
			latest:   func() (int64, error) { panic("latest must not be called") },
			exp:      Range{Start: 2, End: 3},
		},
		{
			name:     "latest error",
			versions: Range{},
			latest:   func() (int64, error) { return 0, errLatest },
			expErr:   errLatest,
		},
		{
			name:      "start beyond latest resolves to an empty range",
			versions:  Range{Start: 6},
			latest:    func() (int64, error) { return 4, nil },
			exp:       Range{Start: 6, End: 5},
			expOutput: "end version not specified, default to latest version + 1, 5\n",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			var out bytes.Buffer
			versions, err := tc.versions.resolve(&out, tc.latest)
			if tc.expErr != nil {
				s.Require().ErrorIs(err, tc.expErr)
				return
			}
			s.Require().NoError(err)
			s.Require().Equal(tc.exp, versions)
			s.Require().Equal(tc.expOutput, out.String())
		})
	}
}

func (s *FlagsSuite) TestCheckNonEmpty() {
	testCases := []struct {
		name      string
		versions  Range
		expErrMsg string
	}{
		{name: "non-empty", versions: Range{Start: 2, End: 3}},
		{name: "start equals end", versions: Range{Start: 3, End: 3}, expErrMsg: "invalid version range: 3 >= 3"},
		{name: "start beyond end", versions: Range{Start: 6, End: 5}, expErrMsg: "invalid version range: 6 >= 5"},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			err := tc.versions.checkNonEmpty()
			if tc.expErrMsg != "" {
				s.Require().EqualError(err, tc.expErrMsg)
				return
			}
			s.Require().NoError(err)
		})
	}
}

func (s *FlagsSuite) TestChunks() {
	testCases := []struct {
		name      string
		versions  Range
		size      int
		stopAfter int
		expChunks []Range
		expPanic  bool
	}{
		{name: "even split", versions: Range{Start: 1, End: 5}, size: 2, expChunks: []Range{{1, 3}, {3, 5}}},
		{name: "short last chunk", versions: Range{Start: 1, End: 6}, size: 2, expChunks: []Range{{1, 3}, {3, 5}, {5, 6}}},
		{name: "one version per chunk", versions: Range{Start: 4, End: 6}, size: 1, expChunks: []Range{{4, 5}, {5, 6}}},
		{name: "size beyond the range", versions: Range{Start: 4, End: 6}, size: 10, expChunks: []Range{{4, 6}}},
		{name: "huge size does not overflow", versions: Range{Start: 1 << 62, End: 1<<62 + 3}, size: math.MaxInt, expChunks: []Range{{1 << 62, 1<<62 + 3}}},
		{name: "empty range", versions: Range{Start: 3, End: 3}, size: 2},
		{name: "breaking out of the loop stops the chunks", versions: Range{Start: 1, End: 6}, size: 2, stopAfter: 1, expChunks: []Range{{1, 3}}},
		{name: "zero size panics", versions: Range{Start: 1, End: 3}, size: 0, expPanic: true},
		{name: "negative size panics", versions: Range{Start: 1, End: 3}, size: -1, expPanic: true},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			if tc.expPanic {
				s.Require().Panics(func() { tc.versions.chunks(tc.size) })
				return
			}
			var got []Range
			for c := range tc.versions.chunks(tc.size) {
				got = append(got, c)
				if len(got) == tc.stopAfter {
					break
				}
			}
			s.Require().Equal(tc.expChunks, got)
		})
	}
}

func (s *FlagsSuite) TestBounds() {
	testCases := []struct {
		name            string
		versions        Range
		version         int64
		expBeforeStart  bool
		expAtOrAfterEnd bool
	}{
		{name: "below start", versions: Range{Start: 2, End: 4}, version: 1, expBeforeStart: true},
		{name: "start is inclusive", versions: Range{Start: 2, End: 4}, version: 2},
		{name: "end is exclusive", versions: Range{Start: 2, End: 4}, version: 4, expAtOrAfterEnd: true},
		{name: "open end has no end", versions: Range{Start: 2}, version: 1 << 40},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.Require().Equal(tc.expBeforeStart, tc.versions.beforeStart(tc.version))
			s.Require().Equal(tc.expAtOrAfterEnd, tc.versions.atOrAfterEnd(tc.version))
		})
	}
}

func (s *FlagsSuite) TestGetZlibLevelFlag() {
	testCases := []struct {
		name      string
		level     string
		expErrMsg string
	}{
		{name: "negative", level: "-1", expErrMsg: "invalid --zlib-level: -1, must be between 0 and 9"},
		{name: "plain", level: "0"},
		{name: "fast", level: "1"},
		{name: "best", level: "9"},
		{name: "above best", level: "10", expErrMsg: errMsgZlibLevelTen},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			cmd := &cobra.Command{}
			cmd.Flags().Int(flagZlibLevel, 6, "")
			s.Require().NoError(cmd.ParseFlags([]string{"--" + flagZlibLevel, tc.level}))

			level, err := getZlibLevelFlag(cmd)
			if tc.expErrMsg != "" {
				s.Require().EqualError(err, tc.expErrMsg)
				return
			}
			s.Require().NoError(err)
			s.Require().Equal(tc.level, strconv.Itoa(level))
		})
	}
}

func (s *FlagsSuite) TestGetStoresOrDefault() {
	testCases := []struct {
		name          string
		args          []string
		defaultStores []string
		exp           []string
		expErrMsg     string
	}{
		{name: "flag overrides defaults", args: []string{"--" + flagStores, testStoreKey + " " + testOtherStoreKey}, defaultStores: []string{"acc"}, exp: []string{testStoreKey, testOtherStoreKey}},
		{name: "empty flag uses defaults", defaultStores: []string{testOtherStoreKey}, exp: []string{testOtherStoreKey}},
		{name: "empty flag and no defaults", expErrMsg: errMsgNoStores},
		{name: "blank flag uses defaults", args: []string{"--" + flagStores, " "}, defaultStores: []string{testOtherStoreKey}, exp: []string{testOtherStoreKey}},
		{name: "blank flag and no defaults", args: []string{"--" + flagStores, " "}, expErrMsg: errMsgNoStores},
		{name: "repeated spaces give no blank store", args: []string{"--" + flagStores, " " + testStoreKey + "  " + testOtherStoreKey + " "}, exp: []string{testStoreKey, testOtherStoreKey}},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			cmd := &cobra.Command{}
			cmd.Flags().String(flagStores, "", "")
			s.Require().NoError(cmd.ParseFlags(tc.args))

			stores, err := GetStoresOrDefault(cmd, tc.defaultStores)
			if tc.expErrMsg != "" {
				s.Require().EqualError(err, tc.expErrMsg)
				return
			}
			s.Require().NoError(err)
			s.Require().Equal(tc.exp, stores)
		})
	}
}

func (s *FlagsSuite) TestCheckStoreName() {
	testCases := []struct {
		name      string
		storeName string
		expErr    bool
	}{
		{name: "valid", storeName: testStoreKey},
		{name: "empty", storeName: "", expErr: true},
		{name: "padded with a space", storeName: " " + testStoreKey, expErr: true},
		{name: "two names separated by a space", storeName: testStoreKey + " " + testOtherStoreKey, expErr: true},
		{name: "tab", storeName: testStoreKey + "\t", expErr: true},
		{name: "newline", storeName: testStoreKey + "\n", expErr: true},
		{name: "non-breaking space", storeName: testStoreKey + "\u00a0", expErr: true},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			err := checkStoreName(tc.storeName)
			if tc.expErr {
				s.Require().ErrorIs(err, errInvalidStoreName)
				return
			}
			s.Require().NoError(err)
		})
	}
}

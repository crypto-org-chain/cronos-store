package client

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
)

func ListDefaultStoresCmd(stores []string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "default-stores",
		Short: "List the store names in current binary version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, name := range stores {
				fmt.Println(name)
			}

			return nil
		},
	}
	return cmd
}

var (
	errNoStores         = errors.New("no stores")
	errInvalidStoreName = errors.New("invalid store name")
)

// checkStoreName applies the rule --stores already implies by splitting on whitespace: a store name is non-empty with no whitespace.
func checkStoreName(name string) error {
	if name == "" || strings.ContainsFunc(name, unicode.IsSpace) {
		return fmt.Errorf("%w: %q", errInvalidStoreName, name)
	}
	return nil
}

// GetStoresOrDefault treats a blank --stores like an unset one, and returns errNoStores if the defaults are empty too.
func GetStoresOrDefault(cmd *cobra.Command, defaultStores []string) ([]string, error) {
	flagValue, err := cmd.Flags().GetString(flagStores)
	if err != nil {
		return nil, err
	}
	return orDefaultStores(strings.Fields(flagValue), defaultStores)
}

func orDefaultStores(stores, defaultStores []string) ([]string, error) {
	if len(stores) > 0 {
		return stores, nil
	}
	if len(defaultStores) == 0 {
		return nil, errNoStores
	}
	return defaultStores, nil
}

//go:build !objstore
// +build !objstore

package rootmulti

import (
	"fmt"

	"github.com/crypto-org-chain/cronos-store/memiavl"

	"github.com/cosmos/cosmos-sdk/store/v2/types"
)

func (rs *Store) GetObjKVStore(key types.StoreKey) types.ObjKVStore {
	panic("placeholder does not support GetObjKVStore")
}

func (rs *Store) loadExtraStore(db *memiavl.DB, key types.StoreKey, params storeParams) (types.CommitStore, error) {
	panic(fmt.Sprintf("unrecognized store type %v", params.typ))
}

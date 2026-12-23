package memiavl

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
)

// Node interface encapsulate the interface of both PersistedNode and MemNode.
type Node interface {
	Height() uint8
	IsLeaf() bool
	Size() int64
	Version() uint32
	Key() []byte
	Value() []byte
	Left() Node
	Right() Node
	// Hash may alias node or snapshot memory; use SafeHash to retain it.
	Hash() []byte
	SafeHash() []byte

	// PersistedNode clone a new node, MemNode modify in place
	Mutate(version, cowVersion uint32) *MemNode

	// Get query the value for a key, it's put into interface because a specialized implementation is more efficient.
	Get(key []byte) ([]byte, uint32)
	GetByIndex(uint32) ([]byte, []byte)
}

// setRecursive do set operation.
// it always do modification and return new `MemNode`, even if the value is the same.
// also returns if it's an update or insertion, if update, the tree height and balance is not changed.
func setRecursive(node Node, key, value []byte, version, cowVersion uint32) (*MemNode, bool) {
	if node == nil {
		return newLeafNode(key, value, version), true
	}

	nodeKey := node.Key()
	if node.IsLeaf() {
		switch bytes.Compare(key, nodeKey) {
		case -1:
			return &MemNode{
				height:  1,
				size:    2,
				version: version,
				key:     nodeKey,
				left:    newLeafNode(key, value, version),
				right:   node,
			}, false
		case 1:
			return &MemNode{
				height:  1,
				size:    2,
				version: version,
				key:     key,
				left:    node,
				right:   newLeafNode(key, value, version),
			}, false
		default:
			newNode := node.Mutate(version, cowVersion)
			newNode.value = value
			return newNode, true
		}
	} else {
		var (
			newChild, newNode *MemNode
			updated           bool
		)
		if bytes.Compare(key, nodeKey) == -1 {
			newChild, updated = setRecursive(node.Left(), key, value, version, cowVersion)
			newNode = node.Mutate(version, cowVersion)
			newNode.left = newChild
		} else {
			newChild, updated = setRecursive(node.Right(), key, value, version, cowVersion)
			newNode = node.Mutate(version, cowVersion)
			newNode.right = newChild
		}

		if !updated {
			newNode.updateHeightSize()
			newNode = newNode.reBalance(version, cowVersion)
		}

		return newNode, updated
	}
}

// removeRecursive returns:
// - (nil, origNode, nil) -> nothing changed in subtree
// - (value, nil, newKey) -> leaf node is removed
// - (value, new node, newKey) -> subtree changed
func removeRecursive(node Node, key []byte, version, cowVersion uint32) ([]byte, Node, []byte) {
	if node == nil {
		return nil, nil, nil
	}

	if node.IsLeaf() {
		if bytes.Equal(node.Key(), key) {
			return node.Value(), nil, nil
		}
		return nil, node, nil
	}

	if bytes.Compare(key, node.Key()) == -1 {
		value, newLeft, newKey := removeRecursive(node.Left(), key, version, cowVersion)
		if value == nil {
			return nil, node, nil
		}
		if newLeft == nil {
			return value, node.Right(), node.Key()
		}
		newNode := node.Mutate(version, cowVersion)
		newNode.left = newLeft
		newNode.updateHeightSize()
		return value, newNode.reBalance(version, cowVersion), newKey
	}

	value, newRight, newKey := removeRecursive(node.Right(), key, version, cowVersion)
	if value == nil {
		return nil, node, nil
	}
	if newRight == nil {
		return value, node.Left(), nil
	}

	newNode := node.Mutate(version, cowVersion)
	newNode.right = newRight
	if newKey != nil {
		newNode.key = newKey
	}
	newNode.updateHeightSize()
	return value, newNode.reBalance(version, cowVersion), nil
}

// appendHashPreimage appends node's hash preimage, which must match the official IAVL encoding.
func appendHashPreimage(dst []byte, node Node) []byte {
	dst = binary.AppendVarint(dst, int64(node.Height()))
	dst = binary.AppendVarint(dst, node.Size())
	dst = binary.AppendVarint(dst, int64(node.Version()))
	if node.IsLeaf() {
		// Hashing the value lets proofs omit it (ProofLeafNode.ValueHash).
		valueHash := sha256.Sum256(node.Value())
		dst = appendLengthPrefixed(dst, node.Key())
		return appendLengthPrefixed(dst, valueHash[:])
	}
	// inner nodes write no key
	dst = appendLengthPrefixed(dst, node.Left().Hash())
	return appendLengthPrefixed(dst, node.Right().Hash())
}

func appendLengthPrefixed(dst, bz []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(bz)))
	return append(dst, bz...)
}

// hashNodeInto hashes node's children first if they are not hashed yet; the out-parameter lets MemNode hash straight into its inline array.
func hashNodeInto(node Node, out *[SizeHash]byte) {
	// sized for typical preimages; a longer key spills to the heap.
	var scratch [256]byte
	*out = sha256.Sum256(appendHashPreimage(scratch[:0], node))
}

// HashNode computes the hash of the node.
func HashNode(node Node) []byte {
	if node == nil {
		return nil
	}
	var out [SizeHash]byte
	hashNodeInto(node, &out)
	return out[:]
}

// VerifyHash compare node's cached hash with computed one
func VerifyHash(node Node) bool {
	return bytes.Equal(HashNode(node), node.Hash())
}

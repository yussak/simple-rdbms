// Package index は整数キーから行の保存位置を引く索引を提供する。
package index

import (
	"slices"
	"sort"

	"simple-rdbms/storage"
)

const maxKeys = 16

// Tree はメモリ上のB+木。ゼロ値は空の木として使える。
type Tree struct {
	root *node
}

type node struct {
	keys []int64
	// 葉では各キーに対応する行の位置を持つ。同じキーの行は挿入順で格納する。
	locations [][]storage.RowLocation
	// 内部ノードでは、各キーが右側の子に含まれる最小キーを表す。
	children []*node
}

// Insert はキーと行の位置を追加する。
func (t *Tree) Insert(key int64, location storage.RowLocation) {
	if t.root == nil {
		t.root = &node{}
	}
	separator, right := t.root.insert(key, location)
	if right != nil {
		t.root = &node{
			keys:     []int64{separator},
			children: []*node{t.root, right},
		}
	}
}

// Lookup はキーに対応するすべての行の位置を挿入順で返す。
func (t *Tree) Lookup(key int64) []storage.RowLocation {
	n := t.root
	if n == nil {
		return nil
	}
	for len(n.children) != 0 {
		n = n.children[n.childIndex(key)]
	}
	i, found := slices.BinarySearch(n.keys, key)
	if !found {
		return nil
	}
	return slices.Clone(n.locations[i])
}

func (n *node) childIndex(key int64) int {
	return sort.Search(len(n.keys), func(i int) bool { return n.keys[i] > key })
}

// insert は分割が必要だった場合に、右のノードと親へ渡す境界キーを返す。
func (n *node) insert(key int64, location storage.RowLocation) (int64, *node) {
	if len(n.children) == 0 {
		i, found := slices.BinarySearch(n.keys, key)
		if found {
			n.locations[i] = append(n.locations[i], location)
			return 0, nil
		}
		n.keys = slices.Insert(n.keys, i, key)
		n.locations = slices.Insert(n.locations, i, []storage.RowLocation{location})
		if len(n.keys) <= maxKeys {
			return 0, nil
		}
		mid := len(n.keys) / 2
		right := &node{
			keys:      slices.Clone(n.keys[mid:]),
			locations: slices.Clone(n.locations[mid:]),
		}
		n.keys = slices.Delete(n.keys, mid, len(n.keys))
		n.locations = slices.Delete(n.locations, mid, len(n.locations))
		return right.keys[0], right
	}

	i := n.childIndex(key)
	separator, child := n.children[i].insert(key, location)
	if child == nil {
		return 0, nil
	}
	n.keys = slices.Insert(n.keys, i, separator)
	n.children = slices.Insert(n.children, i+1, child)
	if len(n.keys) <= maxKeys {
		return 0, nil
	}
	// 内部ノードでは、中央の境界キーを親へ移す。
	mid := len(n.keys) / 2
	separator = n.keys[mid]
	right := &node{
		keys:     slices.Clone(n.keys[mid+1:]),
		children: slices.Clone(n.children[mid+1:]),
	}
	n.keys = slices.Delete(n.keys, mid, len(n.keys))
	n.children = slices.Delete(n.children, mid+1, len(n.children))
	return separator, right
}

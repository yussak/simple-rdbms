package index_test

import (
	"slices"
	"testing"

	"simple-rdbms/index"
	"simple-rdbms/storage"
)

func TestLookupAfterNodeSplits(t *testing.T) {
	var tree index.Tree
	if got := tree.Lookup(42); len(got) != 0 {
		t.Fatalf("空の木から行が見つかった: %v", got)
	}

	// 途中のノードまで分割される件数を、キー順とは異なる順番で挿入する。
	const count = 1024
	for i := range count {
		key := int64((i * 37) % count * 2)
		tree.Insert(key, storage.RowLocation{Page: key / 64, Slot: int(key % 64)})
	}
	for i := range count {
		key := int64(i * 2)
		want := []storage.RowLocation{{Page: key / 64, Slot: int(key % 64)}}
		if got := tree.Lookup(key); !slices.Equal(got, want) {
			t.Fatalf("キー %d: 取得=%v、期待=%v", key, got, want)
		}
		if got := tree.Lookup(key + 1); len(got) != 0 {
			t.Fatalf("存在しないキー %d から行が見つかった: %v", key+1, got)
		}
	}
}

func TestLookupKeepsAllLocationsForSameKey(t *testing.T) {
	var tree index.Tree
	want := []storage.RowLocation{{Page: 7, Slot: 2}, {Page: 9, Slot: 1}, {Page: 9, Slot: 2}}
	tree.Insert(42, want[0])
	for key := int64(0); key < 100; key++ {
		if key != 42 {
			tree.Insert(key, storage.RowLocation{Page: 1, Slot: int(key)})
		}
	}
	for _, location := range want[1:] {
		tree.Insert(42, location)
	}
	got := tree.Lookup(42)
	if !slices.Equal(got, want) {
		t.Fatalf("取得=%v、期待=%v", got, want)
	}
	got[0] = storage.RowLocation{}
	if again := tree.Lookup(42); !slices.Equal(again, want) {
		t.Fatalf("検索結果の変更で索引が変わった: %v", again)
	}
}

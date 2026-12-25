package crud

import (
	"bytes"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

func TestShareNFTCollectionsPreservesPage(t *testing.T) {
	first := models.NFTCollection{Address: testAlice, CollectionContent: map[string]any{"name": "first"}}
	second := models.NFTCollection{Address: testBob, CollectionContent: map[string]any{"name": "second"}}
	missing := models.AccountAddress(testCarol)
	items := make([]models.NFTItem, 100)
	for i := range items {
		items[i] = models.NFTItem{Index: strconv.Itoa(i), CollectionAddress: &first.Address, Collection: &first}
	}
	items = append(items,
		models.NFTItem{CollectionAddress: &second.Address, Collection: &second},
		models.NFTItem{CollectionAddress: &missing},
		models.NFTItem{},
	)
	want, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}

	// Only the last item of the first collection carries its payload from SQL.
	for i := range 99 {
		items[i].Collection = nil
	}
	shareNFTCollections(items)
	for i := range 100 {
		if items[i].Collection != &first {
			t.Fatalf("item %d did not reuse the collection", i)
		}
	}
	got, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("sharing collection objects changed the JSON page")
	}
}

package v2

import (
	"context"

	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

// Keep the two address sets independent: a metadata subscriber and an address
// book subscriber can match different rows of the same snapshot.
type enrichmentFields uint8

const (
	wantBook enrichmentFields = 1 << iota
	wantMetadata
)

type enrichmentPlan struct {
	rows     []enrichmentFields
	complete int
}

func (plan *enrichmentPlan) include(n Notification, client *Client) {
	client.mu.Lock()
	defer client.mu.Unlock()
	s := &client.Subscription
	if !client.Connected || !s.IncludeAddressBook && !s.IncludeMetadata {
		return
	}

	var wanted enrichmentFields
	if s.IncludeAddressBook {
		wanted |= wantBook
	}
	if s.IncludeMetadata {
		wanted |= wantMetadata
	}
	// Mark rows under the subscription lock. Collect their addresses once,
	// outside all client and manager locks.
	mark := func(i, count int) {
		if plan.rows == nil {
			plan.rows = make([]enrichmentFields, count)
		}
		if plan.rows[i] == wantBook|wantMetadata {
			return
		}
		plan.rows[i] |= wanted
		if plan.rows[i] == wantBook|wantMetadata {
			plan.complete++
		}
	}
	switch n := n.(type) {
	case *TransactionsNotification:
		n.forEachMatch(s, func(i int) { mark(i, len(n.Transactions)) })
	case *ActionsNotification:
		n.forEachMatch(s, func(i int) { mark(i, len(n.Actions)) })
	case *TraceNotification:
		// A trace subscription requests the entire snapshot.
		if n.matches(s) {
			mark(0, 1)
		}
	}
}

func (plan enrichmentPlan) apply(ctx context.Context, n Notification) {
	if len(plan.rows) == 0 {
		return
	}
	addresses := make(map[indexModels.AccountAddress]enrichmentFields)
	for i, fields := range plan.rows {
		if fields == 0 {
			continue
		}
		add := func(address indexModels.AccountAddress) { addresses[address] |= fields }
		switch n := n.(type) {
		case *TransactionsNotification:
			visitTransactionAddresses(&n.Transactions[i], add)
		case *ActionsNotification:
			for _, address := range n.ActionAddresses[i] {
				add(address)
			}
		case *TraceNotification:
			for _, tx := range n.Transactions {
				visitTransactionAddresses(tx, add)
			}
			for _, row := range n.actionAddresses {
				for _, address := range row {
					add(address)
				}
			}
		}
	}
	if len(addresses) == 0 {
		return
	}
	var book, metadata []indexModels.AccountAddress
	for address, fields := range addresses {
		if fields&wantBook != 0 {
			book = append(book, address)
		}
		if fields&wantMetadata != 0 {
			metadata = append(metadata, address)
		}
	}
	addressBook, meta := fetchAddressBookAndMetadata(ctx, book, metadata, len(book) > 0, len(metadata) > 0)
	switch n := n.(type) {
	case *TransactionsNotification:
		n.AddressBook, n.Metadata = addressBook, meta
	case *ActionsNotification:
		n.AddressBook, n.Metadata = addressBook, meta
	case *TraceNotification:
		n.AddressBook, n.Metadata = addressBook, meta
	}
}

// Preselection only controls enrichment. Delivery still checks the current
// subscription and advances replay watermarks even for filtered events.
func (manager *ClientManager) enrichForSubscribers(ctx context.Context, n Notification, targets clientSet) {
	if config.EnrichmentReader == nil {
		return
	}
	var plan enrichmentPlan
	for id := range targets {
		manager.mu.RLock()
		client := manager.clients[id]
		manager.mu.RUnlock()
		if client != nil {
			plan.include(n, client)
			if plan.rows != nil && plan.complete == len(plan.rows) {
				break
			}
		}
	}
	plan.apply(ctx, n)
}

func (s *replaySession) enrichSnapshot(n Notification) {
	if config.EnrichmentReader == nil {
		return
	}
	var plan enrichmentPlan
	plan.include(n, s.client)
	plan.apply(s.ctx, n)
}

package v2

import (
	"sync"

	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

// Trace lifetimes are independent of subscription lifetimes. Updates take
// client.mu before this lock. Routing copies the group and releases the lock
// before touching any client, including clients with a blocking replay writer.
type traceRecipients struct {
	mu       sync.Mutex
	byHash   map[indexModels.HashType]map[*Client]struct{}
	inFlight map[indexModels.HashType]int
}

func newTraceRecipients() *traceRecipients {
	return &traceRecipients{
		byHash:   make(map[indexModels.HashType]map[*Client]struct{}),
		inFlight: make(map[indexModels.HashType]int),
	}
}

// Keep a final hint routable while an earlier speculative read or delivery is
// still in flight. Its first recipient may not have been recorded yet.
func (r *traceRecipients) begin(key indexModels.HashType) {
	r.mu.Lock()
	r.inFlight[key]++
	r.mu.Unlock()
}

func (r *traceRecipients) end(key indexModels.HashType) {
	r.mu.Lock()
	r.inFlight[key]--
	if r.inFlight[key] == 0 {
		delete(r.inFlight, key)
	}
	r.mu.Unlock()
}

func (r *traceRecipients) interested(key indexModels.HashType) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.byHash[key]) != 0 || r.inFlight[key] != 0
}

func (r *traceRecipients) clients(key indexModels.HashType) []*Client {
	r.mu.Lock()
	defer r.mu.Unlock()
	group := r.byHash[key]
	clients := make([]*Client, 0, len(group))
	for c := range group {
		clients = append(clients, c)
	}
	return clients
}

func (r *traceRecipients) set(key indexModels.HashType, c *Client, keep bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	group := r.byHash[key]
	if keep {
		if group == nil {
			group = make(map[*Client]struct{})
			r.byHash[key] = group
		}
		group[c] = struct{}{}
		return
	}
	delete(group, c)
	if len(group) == 0 {
		delete(r.byHash, key)
	}
}

// Only a delivery that passed the client's filters can require an outward
// invalidation. Replay can independently need a version reset for the same key.
func (c *Client) setTracePending(key indexModels.HashType, pending bool) {
	if c.TracesForPotentialInvalidation[key] == pending {
		return
	}
	if pending {
		c.TracesForPotentialInvalidation[key] = true
	} else {
		delete(c.TracesForPotentialInvalidation, key)
	}
	if c.replay != nil {
		if _, watching := c.replay.watched[key]; watching {
			return
		}
	}
	if c.invalidations != nil {
		c.invalidations.set(key, c, pending)
	}
}

// Track a replay read before Redis I/O and buffered live traces before they
// reach AdjustForClient. Unrelated invalidations never enter the replay buffer.
func (s *replaySession) watch(key indexModels.HashType) {
	if _, ok := s.watched[key]; ok {
		return
	}
	s.watched[key] = struct{}{}
	s.manager.invalidations.set(key, s.client, true)
}

func (s *replaySession) releaseWatches(keepSnapshots bool) {
	for key := range s.watched {
		if keepSnapshots && s.hasTraceSnapshot(key) {
			continue
		}
		delete(s.watched, key)
		if !s.client.TracesForPotentialInvalidation[key] {
			s.manager.invalidations.set(key, s.client, false)
		}
	}
}

func (s *replaySession) hasTraceSnapshot(key indexModels.HashType) bool {
	for _, kind := range []EventType{EventTransactions, EventActions, EventTrace} {
		if _, ok := s.snapshots[notificationKey{kind: kind, entity: string(key)}]; ok {
			return true
		}
	}
	return false
}

// Completion is internal. Queue it in delivery order during replay so an older
// buffered pending event cannot restore the entry after completion.
type traceCompleted struct {
	key indexModels.HashType
}

func (n traceCompleted) AdjustForClient(c *Client) any {
	c.setTracePending(n.key, false)
	return nil
}

func provisionalTrace(n Notification) indexModels.HashType {
	switch n := n.(type) {
	case *TransactionsNotification:
		if n.Finality != indexModels.FinalityStateFinalized {
			return n.TraceExternalHashNorm
		}
	case *ActionsNotification:
		if n.Finality != indexModels.FinalityStateFinalized {
			return n.TraceExternalHashNorm
		}
	case *TraceNotification:
		if n.Finality != indexModels.FinalityStateFinalized {
			return n.TraceExternalHashNorm
		}
	}
	return ""
}

// Only verified whole-trace finality can retire other clients' pending
// entries. Action finality alone can ignore some uncommitted leaf messages.
func completedTrace(n Notification) indexModels.HashType {
	switch n := n.(type) {
	case *TransactionsNotification:
		if n.Finality == indexModels.FinalityStateFinalized && !n.traceIncomplete {
			return n.TraceExternalHashNorm
		}
	case *ActionsNotification:
		if n.traceFinalized && n.Finality == indexModels.FinalityStateFinalized {
			return n.TraceExternalHashNorm
		}
	case traceCompleted:
		return n.key
	}
	return ""
}

func (manager *ClientManager) deliver(delivery notificationDelivery) {
	n := delivery.notification
	// Resolve here, after all preceding broadcasts have been applied. Looking
	// up recipients in the producer can miss the first event of a trace.
	if invalidation, ok := n.(*TraceInvalidatedNotification); ok {
		manager.deliverTo(manager.invalidations.clients(invalidation.TraceExternalHashNorm), n)
		return
	}

	manager.mu.RLock()
	clients := make([]*Client, 0, len(delivery.targets))
	for id := range delivery.targets {
		if client := manager.clients[id]; client != nil {
			clients = append(clients, client)
		}
	}
	manager.mu.RUnlock()
	manager.deliverTo(clients, n)
	if key := provisionalTrace(n); key != "" {
		manager.invalidations.end(key)
	}
	if key := completedTrace(n); key != "" {
		// Clean up even if the address, action or body filter has changed.
		manager.deliverTo(manager.invalidations.clients(key), traceCompleted{key})
	}
}

func (manager *ClientManager) deliverTo(clients []*Client, notification Notification) {
	for _, client := range clients {
		client.mu.Lock()
		var err error
		if client.Connected {
			err = client.acceptNotificationLocked(notification)
		}
		client.mu.Unlock()
		if err != nil {
			go disconnectClient(manager, client, err)
		}
	}
}

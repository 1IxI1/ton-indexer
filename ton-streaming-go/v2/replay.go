package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"time"

	indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"
)

type deliveryVersion struct {
	seq     uint64
	actions uint64 // classification can change without advancing the trace sequence
	partial bool   // pending-tail notifications are subsets of full snapshots
	deleted bool   // LT=0; seq retains the last known positive LT
}

type clientMessage struct {
	data    []byte
	replay  bool          // replay messages use a write deadline on WebSocket
	flushed chan struct{} // internal marker, acknowledged after preceding transport writes
}

type notificationKey struct {
	kind     EventType
	entity   string
	finality indexModels.FinalityState // account states have independent confirmed/finalized keys
}

const maxReplayBufferEvents = 4096

// After replay, only the finite set of snapshot identities remains. Live
// delivery may advance these watermarks but cannot add new identities.
type replaySession struct {
	manager   *ClientManager
	client    *Client
	ctx       context.Context
	cancel    context.CancelFunc
	active    bool
	again     bool
	pending   []Notification   // all mutable fields below are guarded by client.mu
	byEntity  map[string][]int // positions in pending, discarded with the buffer
	snapshots map[notificationKey]deliveryVersion
}

// Repeated requests share one worker. The next pass reads the then-current
// subscription; there is no saved subscription or per-request task queue.
func (manager *ClientManager) requestReplayLocked(c *Client) *replaySession {
	if c.replay != nil && c.replay.active {
		c.replay.again = true
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	s := &replaySession{manager: manager, client: c, ctx: ctx, cancel: cancel, active: true,
		snapshots: make(map[notificationKey]deliveryVersion)}
	c.replay = s
	return s
}

func notificationIdentity(n Notification) (notificationKey, deliveryVersion) {
	switch n := n.(type) {
	case *TransactionsNotification:
		return notificationKey{kind: EventTransactions, entity: string(n.TraceExternalHashNorm)}, n.version
	case *ActionsNotification:
		return notificationKey{kind: EventActions, entity: string(n.TraceExternalHashNorm)}, n.version
	case *TraceNotification:
		return notificationKey{kind: EventTrace, entity: string(n.TraceExternalHashNorm)}, n.version
	case *TraceInvalidatedNotification:
		return notificationKey{kind: EventTraceInvalidated, entity: string(n.TraceExternalHashNorm)}, deliveryVersion{}
	case *AccountStateNotification:
		return notificationKey{EventAccountStateChange, string(n.Account), n.Finality}, n.version
	case *JettonsNotification:
		return notificationKey{EventJettonsChange, string(n.Jetton.Address), n.Finality}, n.version
	}
	return notificationKey{}, deliveryVersion{}
}

var actionVersionSeed = maphash.MakeSeed()

// Keep a fixed-size revision of the classification, excluding enrichment.
// AncestorType affects client filtering but is omitted from the action JSON.
func actionVersion(n Notification) (uint64, bool) {
	var actions []*indexModels.Action
	switch n := n.(type) {
	case *ActionsNotification:
		actions = n.Actions
	case *TraceNotification:
		if n.Actions != nil {
			actions = *n.Actions
		}
	}
	var hash maphash.Hash
	hash.SetSeed(actionVersionSeed)
	enc := json.NewEncoder(&hash)
	for _, action := range actions {
		if err := enc.Encode(action); err != nil {
			// Leave error handling to normal, client-filtered serialization.
			return 0, false
		}
		if err := enc.Encode(action.AncestorType); err != nil {
			return 0, false
		}
	}
	return hash.Sum64(), true
}

func (s *replaySession) resetTrace(hash string) {
	for _, kind := range []EventType{EventTransactions, EventActions, EventTrace} {
		key := notificationKey{kind: kind, entity: hash}
		if _, known := s.snapshots[key]; known {
			s.snapshots[key] = deliveryVersion{}
		}
	}
}

// A deletion has no operation LT. For a single Redis key the read boundary
// still orders it against earlier live events, in either direction.
func (s *replaySession) coverBufferedAccount(key notificationKey, version deliveryVersion, beforeRead int) {
	for _, pos := range s.byEntity[key.entity] {
		if pos >= beforeRead {
			break
		}
		buffered, v := notificationIdentity(s.pending[pos])
		if buffered != key || version.seq != 0 && v.seq != 0 {
			continue
		}
		s.pending[pos] = nil
		if previous := s.snapshots[key]; v.seq > previous.seq {
			previous.seq = v.seq
			s.snapshots[key] = previous
		}
	}
}

// Invalidation removes the Redis key before publishing. A successful read
// started after it belongs to a new generation, even if update_seq restarted.
// Retire the entire old generation, including any higher sequence numbers.
func (s *replaySession) coverBuffered(n Notification, beforeRead int) *TraceInvalidatedNotification {
	key, version := notificationIdentity(n)
	if key.kind == EventAccountStateChange || key.kind == EventJettonsChange {
		s.coverBufferedAccount(key, version, beforeRead)
		return nil
	}
	positions := s.byEntity[key.entity]
	seenUpdate := false
	for i := len(positions) - 1; i >= 0; i-- {
		pos := positions[i]
		if (beforeRead >= 0 && pos >= beforeRead) || s.pending[pos] == nil {
			continue
		}
		if invalidation, ok := s.pending[pos].(*TraceInvalidatedNotification); ok {
			// Without a read boundary, only a subsequent update proves that
			// the trace was recreated. A trailing invalidation is still live.
			if beforeRead < 0 && !seenUpdate {
				continue
			}
			for _, old := range positions[:i+1] {
				s.pending[old] = nil
			}
			s.byEntity[key.entity] = positions[i+1:]
			s.resetTrace(key.entity)
			return invalidation
		}
		seenUpdate = true
		// Different action revisions at one sequence are not ordered by
		// their hashes. The read supersedes classifications queued before it.
		buffered, v := notificationIdentity(s.pending[pos])
		if beforeRead >= 0 && (key.kind == EventActions || key.kind == EventTrace) && buffered == key && v.seq == version.seq {
			s.pending[pos] = nil
		}
	}
	return nil
}

func (s *replaySession) acceptAccount(key notificationKey, version deliveryVersion, snapshot bool) bool {
	confirmed := key.finality == indexModels.FinalityStateConfirmed
	other := key
	other.finality = indexModels.FinalityStateConfirmed
	if confirmed {
		other.finality = indexModels.FinalityStateFinalized
	}
	previous, known := s.snapshots[key]
	if !snapshot && !known {
		return true
	}
	peer, peerKnown := s.snapshots[other]
	if snapshot && !peerKnown {
		// Track both finalities, with an empty slot distinct from a deletion.
		s.snapshots[other] = deliveryVersion{}
	}
	if version.seq == 0 {
		// Redis writes nonexist with LT=0, even when replacing a positive
		// LT. Preserve that floor so a delayed old state cannot recreate it.
		if !snapshot && previous.deleted && (!confirmed || peer.seq <= previous.seq) {
			return false
		}
		if confirmed && peer.deleted && (previous.deleted || previous.seq <= peer.seq) {
			return false
		}
		version.deleted = true
		version.seq = previous.seq
		if confirmed || peer.deleted {
			version.seq = max(version.seq, peer.seq)
		}
	} else {
		if version.seq < previous.seq || version.seq == previous.seq && (!snapshot || previous.deleted) {
			return false
		}
		if confirmed && version.seq <= peer.seq {
			return false
		}
	}
	s.snapshots[key] = version
	return true
}

// Check only identities discovered by replay. An unrelated live event leaves
// no history behind. Both account finalities belong to the same initial entity.
func (s *replaySession) accept(n Notification, snapshot bool) bool {
	if invalidation, ok := n.(*TraceInvalidatedNotification); ok {
		s.resetTrace(string(invalidation.TraceExternalHashNorm))
		return true
	}
	key, version := notificationIdentity(n)
	if key.kind == EventAccountStateChange || key.kind == EventJettonsChange {
		return s.acceptAccount(key, version, snapshot)
	}
	previous, known := s.snapshots[key]
	if !snapshot && !known {
		return true
	}
	if version.seq != 0 && version.seq < previous.seq {
		return false
	}
	same := !snapshot && version.seq != 0 && version.seq == previous.seq
	if key.kind == EventActions || key.kind == EventTrace {
		var ok bool
		version.actions, ok = actionVersion(n)
		same = same && ok && version.actions == previous.actions
	}
	if same && (!previous.partial || version.partial) {
		return false
	}
	s.snapshots[key] = version
	return true
}

func (s *replaySession) buffer(n Notification) error {
	if len(s.pending) >= maxReplayBufferEvents {
		return fmt.Errorf("%w: live buffer overflow during replay", errSlowConsumer)
	}
	key, _ := notificationIdentity(n)
	if s.byEntity == nil {
		s.byEntity = make(map[string][]int)
	}
	s.byEntity[key.entity] = append(s.byEntity[key.entity], len(s.pending))
	s.pending = append(s.pending, n)
	return nil
}

func (s *replaySession) send(n Notification, snapshot bool) error {
	return s.sendAt(n, snapshot, -1)
}

func (s *replaySession) sendAt(n Notification, snapshot bool, beforeRead int) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	c := s.client
	c.mu.Lock()
	if !c.Connected {
		c.mu.Unlock()
		return context.Canceled
	}
	var prior, data []byte
	var err error
	if snapshot && len(s.byEntity) != 0 {
		// If the client saw the old generation, close it before the new
		// snapshot changes invalidation tracking for this hash.
		if invalidation := s.coverBuffered(n, beforeRead); invalidation != nil && invalidation.AdjustForClient(c) != nil {
			prior, err = json.Marshal(invalidation)
		}
	}
	if err == nil && s.accept(n, snapshot) {
		if event := n.AdjustForClient(c); event != nil {
			data, err = json.Marshal(event)
		}
	}
	c.mu.Unlock()
	if err != nil {
		return err
	}
	for _, payload := range [...][]byte{prior, data} {
		if payload == nil {
			continue
		}
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-c.done:
			return context.Canceled
		case c.sendChan <- clientMessage{data: payload, replay: true}:
		}
	}
	return nil
}

func (s *replaySession) run(existing bool) {
	defer s.cancel()
	var err error
	for err == nil {
		if err = s.ctx.Err(); err != nil {
			break
		}
		if existing {
			s.client.mu.Lock()
			s.again = false
			s.client.mu.Unlock()
			if err = s.load(); err != nil {
				break
			}
			existing = false
		}
		s.client.mu.Lock()
		if !s.client.Connected {
			s.client.mu.Unlock()
			return
		}
		if s.again {
			existing = true
			s.client.mu.Unlock()
			continue
		}
		pending := s.pending
		s.pending = nil
		s.byEntity = nil
		if len(pending) == 0 {
			s.client.mu.Unlock()
			if err = s.waitForDelivery(); err != nil {
				break
			}
			s.client.mu.Lock()
			if !s.client.Connected {
				s.client.mu.Unlock()
				return
			}
			// Live events and another replay request may arrive while the
			// sender drains. Switch modes atomically with this final check.
			if len(s.pending) != 0 || s.again {
				s.client.mu.Unlock()
				continue
			}
			s.active = false
			if len(s.snapshots) == 0 {
				s.client.replay = nil
			}
			s.client.mu.Unlock()
			return
		}
		s.client.mu.Unlock()
		for _, n := range pending {
			if n == nil {
				continue
			}
			if err = s.send(n, false); err != nil {
				break
			}
		}
	}
	s.client.mu.Lock()
	current := s.client.Connected && s.client.replay == s
	s.client.mu.Unlock()
	if current {
		disconnectClient(s.manager, s.client, fmt.Errorf("replay failed: %w", err))
	}
}

// Do not hold client.mu while waiting: both the sender and live buffering
// must keep running. Each transport writer acknowledges this marker in order.
func (s *replaySession) waitForDelivery() error {
	flushed := make(chan struct{})
	select {
	case s.client.sendChan <- clientMessage{flushed: flushed}:
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-s.client.done:
		return context.Canceled
	}
	select {
	case <-flushed:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-s.client.done:
		return context.Canceled
	}
}

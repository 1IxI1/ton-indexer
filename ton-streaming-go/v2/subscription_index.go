package v2

import indexModels "github.com/toncenter/ton-indexer/ton-index-go/index/models"

type clientSet map[string]struct{}

func addSubscriber[K comparable](index map[K]clientSet, key K, id string) {
	if index[key] == nil {
		index[key] = make(clientSet)
	}
	index[key][id] = struct{}{}
}

func removeSubscriber[K comparable](index map[K]clientSet, key K, id string) {
	clients := index[key]
	delete(clients, id)
	if len(clients) == 0 {
		delete(index, key)
	}
}

func replaceSubscribers[K comparable](index map[K]clientSet, id string, before, after map[K]struct{}) {
	for key := range before {
		if _, kept := after[key]; !kept {
			removeSubscriber(index, key, id)
		}
	}
	for key := range after {
		if _, kept := before[key]; !kept {
			addSubscriber(index, key, id)
		}
	}
}

func (s *Subscription) routes(kind EventType) bool {
	if _, ok := s.EventTypes[kind]; !ok {
		return false
	}
	if kind == EventTrace {
		return len(s.SubscribedTraces) > 0
	}
	return len(s.SubscribedAddresses) > 0
}

func (manager *ClientManager) addSubscriptionToIndexesLocked(clientID string, subscription *Subscription) {
	manager.replaceIndexesLocked(clientID, &Subscription{}, subscription)
}

func (manager *ClientManager) removeSubscriptionFromIndexesLocked(clientID string, subscription *Subscription) {
	manager.replaceIndexesLocked(clientID, subscription, &Subscription{})
}

func (manager *ClientManager) replaceIndexesLocked(id string, before, after *Subscription) {
	for kind := range validEventTypes {
		had, has := before.routes(kind), after.routes(kind)
		if !had && !has {
			continue
		}
		if !had {
			addSubscriber(manager.eventSubscribers, kind, id)
		} else if !has {
			removeSubscriber(manager.eventSubscribers, kind, id)
		}
		oldRoutes, newRoutes := before, after
		if !had {
			oldRoutes = &Subscription{}
		}
		if !has {
			newRoutes = &Subscription{}
		}
		if kind == EventTrace {
			replaceSubscribers(manager.traceSubscribers, id, oldRoutes.SubscribedTraces, newRoutes.SubscribedTraces)
			continue
		}
		index := manager.addressSubscribers[kind]
		if index == nil {
			index = make(map[indexModels.AccountAddress]clientSet)
			manager.addressSubscribers[kind] = index
		}
		replaceSubscribers(index, id, oldRoutes.SubscribedAddresses, newRoutes.SubscribedAddresses)
		if len(index) == 0 {
			delete(manager.addressSubscribers, kind)
		}
	}
}

// updateSubscription changes a live client's subscription and its reverse
// indexes under one lock, so a hint can never observe a half-updated route.
// The callback replaces sets; in-place deletions go through unsubscribe.
func (manager *ClientManager) updateSubscription(client *Client, update func(*Subscription) error) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	client.mu.Lock()
	defer client.mu.Unlock()
	if !client.Connected {
		return nil
	}
	next := client.Subscription
	if err := update(&next); err != nil {
		return err
	}
	manager.replaceIndexesLocked(client.ID, &client.Subscription, &next)
	client.Subscription = next
	return nil
}

// unsubscribe visits only the requested keys. Return the number of address
// and trace routes removed, excluding the event-level membership of the client.
func (manager *ClientManager) unsubscribe(client *Client, addresses []indexModels.AccountAddress, traces TraceSet) int {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	client.mu.Lock()
	defer client.mu.Unlock()
	if !client.Connected {
		return 0
	}
	s := &client.Subscription
	removed := 0
	for _, address := range addresses {
		if _, ok := s.SubscribedAddresses[address]; !ok {
			continue
		}
		delete(s.SubscribedAddresses, address)
		for kind := range s.EventTypes {
			if kind == EventTrace {
				continue
			}
			index := manager.addressSubscribers[kind]
			removeSubscriber(index, address, client.ID)
			removed++
			if len(index) == 0 {
				delete(manager.addressSubscribers, kind)
			}
			if len(s.SubscribedAddresses) == 0 {
				removeSubscriber(manager.eventSubscribers, kind, client.ID)
			}
		}
	}
	for key := range traces {
		if _, ok := s.SubscribedTraces[key]; !ok {
			continue
		}
		delete(s.SubscribedTraces, key)
		removeSubscriber(manager.traceSubscribers, key, client.ID)
		removed++
		if len(s.SubscribedTraces) == 0 {
			removeSubscriber(manager.eventSubscribers, EventTrace, client.ID)
		}
	}
	return removed
}

func (manager *ClientManager) subscribersForAddresses(eventType EventType, addresses []indexModels.AccountAddress,
	finality indexModels.FinalityState) clientSet {
	manager.mu.RLock()
	defer manager.mu.RUnlock()

	candidates := make(clientSet)
	eventAddresses := manager.addressSubscribers[eventType]
	for _, address := range addresses {
		for clientID := range eventAddresses[address] {
			candidates[clientID] = struct{}{}
		}
	}
	return manager.filterConnectedClientsLocked(candidates, finality)
}

func (manager *ClientManager) subscribersForTrace(traceKey indexModels.HashType, finality indexModels.FinalityState) clientSet {
	manager.mu.RLock()
	defer manager.mu.RUnlock()

	return manager.filterConnectedClientsLocked(manager.traceSubscribers[traceKey], finality)
}

func (manager *ClientManager) hasActionRouteLocked(routes []actionRoute, finality indexModels.FinalityState) bool {
	eventAddresses := manager.addressSubscribers[EventActions]
	for _, route := range routes {
		for _, address := range route.Accounts {
			for clientID := range eventAddresses[address] {
				client := manager.clients[clientID]
				if client == nil {
					continue
				}
				client.mu.Lock()
				eligible := client.Connected && client.Subscription.MinFinality <= finality &&
					subscriptionPotentiallyAcceptsActionType(&client.Subscription, route.Type)
				client.mu.Unlock()
				if eligible {
					return true
				}
			}
		}
	}
	return false
}

func subscriptionPotentiallyAcceptsActionType(subscription *Subscription, actionType string) bool {
	if len(subscription.ActionTypes) != 0 && !containsPossibleParsedActionType(subscription.ActionTypes, actionType) {
		return false
	}
	// Live subscriptions always receive a default supported-actions set. Treat
	// an empty set conservatively so internal callers cannot create a false negative.
	return len(subscription.SupportedActionTypes) == 0 ||
		containsPossibleParsedActionType(subscription.SupportedActionTypes, actionType)
}

func containsPossibleParsedActionType(values []string, rawType string) bool {
	for _, value := range values {
		if value == rawType {
			return true
		}
		// ParseRawAction exposes either raw type as extra_currency_transfer when
		// the action contains extra currencies. The hint intentionally stays small,
		// so both results remain possible here.
		if value == "extra_currency_transfer" && (rawType == "ton_transfer" || rawType == "call_contract") {
			return true
		}
	}
	return false
}

func (manager *ClientManager) hasEventSubscribers(eventType EventType, finality indexModels.FinalityState) bool {
	manager.mu.RLock()
	defer manager.mu.RUnlock()

	return manager.hasEligibleClientLocked(manager.eventSubscribers[eventType], finality)
}

func (manager *ClientManager) subscribersForEvent(eventType EventType, finality indexModels.FinalityState) clientSet {
	manager.mu.RLock()
	defer manager.mu.RUnlock()

	return manager.filterConnectedClientsLocked(manager.eventSubscribers[eventType], finality)
}

func (manager *ClientManager) hasEligibleClientLocked(candidates clientSet, finality indexModels.FinalityState) bool {
	for id := range candidates {
		if client := manager.clients[id]; client != nil && client.eligible(finality) {
			return true
		}
	}
	return false
}

func (client *Client) eligible(finality indexModels.FinalityState) bool {
	client.mu.Lock()
	defer client.mu.Unlock()
	return client.Connected && client.Subscription.MinFinality <= finality
}

func (manager *ClientManager) enrichmentNeeds(targets clientSet) (bool, bool) {
	manager.mu.RLock()
	defer manager.mu.RUnlock()

	var addressBook bool
	var metadata bool
	for clientID := range targets {
		client := manager.clients[clientID]
		if client == nil {
			continue
		}
		client.mu.Lock()
		if client.Connected {
			addressBook = addressBook || client.Subscription.IncludeAddressBook
			metadata = metadata || client.Subscription.IncludeMetadata
		}
		client.mu.Unlock()
		if addressBook && metadata {
			break
		}
	}
	return addressBook, metadata
}

func (manager *ClientManager) filterConnectedClientsLocked(candidates clientSet, finality indexModels.FinalityState) clientSet {
	result := make(clientSet)
	for clientID := range candidates {
		if client := manager.clients[clientID]; client != nil && client.eligible(finality) {
			result[clientID] = struct{}{}
		}
	}
	return result
}

func mergeClientSets(destination clientSet, source clientSet) {
	for clientID := range source {
		destination[clientID] = struct{}{}
	}
}

package telegram

import "sync"

// The polling handler enqueues updates. Only the topic worker removes them.
type topicInbox struct {
	mu    sync.Mutex
	items []incoming
	// A coalesced admission signal for the worker or its active wait.
	arrived chan struct{}

	// The worker holds the first item that needs separate handling here.
	pending incoming
}

func newTopicInbox() *topicInbox {
	return &topicInbox{items: make([]incoming, 0, topicQueue), arrived: make(chan struct{}, 1)}
}

func (q *topicInbox) enqueue(item incoming) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == topicQueue {
		return false
	}
	q.items = append(q.items, item)
	select {
	case q.arrived <- struct{}{}:
	default:
	}
	return true
}

func (q *topicInbox) pop() incoming {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return incoming{}
	}
	item := q.items[0]
	last := copy(q.items, q.items[1:])
	q.items[last] = incoming{}
	q.items = q.items[:last]
	return item
}

func (q *topicInbox) next() incoming {
	if q.pending != (incoming{}) {
		item := q.pending
		q.pending = incoming{}
		return item
	}
	return q.pop()
}

// Drain only the messages already available at this checkpoint. Messages
// arriving after the final checkpoint or exceeding the cap start a later turn.
func (q *topicInbox) drainFollowUps(remaining int, active *pendingQuestion) (texts []string, indirect bool) {
	if q.pending != (incoming{}) {
		return nil, false
	}
	for range remaining {
		item := q.pop()
		if item == (incoming{}) {
			break
		}
		if item.blocksFollowUps(active) {
			q.pending = item
			break
		}
		texts = append(texts, item.text)
		indirect = indirect || item.indirect
	}
	return texts, indirect
}

package replication

import (
	"errors"
	"fmt"
	"sort"
)

// PeerRecordSender borrows encoded only for the duration of the call.
// A sender retaining bytes asynchronously must take its own copy.
type PeerRecordSender interface {
	SendFrame(peer string, index uint64, encoded []byte) error
	SendCommitNotice(peer string, confirmedIndex uint64, encoded []byte) error
}

// ConnectionOutbound fans each frame/notice to every configured Replica while
// requiring only one successful enqueue: Primary plus one Replica is quorum in
// both supported topologies. Each reconnecting stream independently
// replays missing frames from the authenticated ordering prefix.
type ConnectionOutbound struct {
	peers  []string
	sender PeerRecordSender
}

func NewConnectionOutbound(peers []string, sender PeerRecordSender) (*ConnectionOutbound, error) {
	if len(peers) < 1 || len(peers) > 2 || sender == nil {
		return nil, errors.New("connection outbound requires one or two peers and a sender")
	}
	peers = append([]string(nil), peers...)
	sort.Strings(peers)
	for index, peer := range peers {
		if peer == "" || index > 0 && peer == peers[index-1] {
			return nil, errors.New("connection outbound peer identity is invalid or duplicated")
		}
	}
	return &ConnectionOutbound{peers: peers, sender: sender}, nil
}

func (o *ConnectionOutbound) QueueFrame(index uint64, encoded []byte) error {
	return o.broadcast(encoded, func(peer string, encoded []byte) error { return o.sender.SendFrame(peer, index, encoded) })
}

func (o *ConnectionOutbound) QueueCommitNotice(confirmedIndex uint64, encoded []byte) error {
	return o.broadcast(encoded, func(peer string, encoded []byte) error {
		return o.sender.SendCommitNotice(peer, confirmedIndex, encoded)
	})
}

func (o *ConnectionOutbound) Acknowledge(string, uint64, uint64) {}

func (o *ConnectionOutbound) broadcast(encoded []byte, send func(peer string, encoded []byte) error) error {
	if len(encoded) == 0 {
		return errors.New("connection outbound record is empty")
	}
	var failures [2]error
	succeeded := 0
	for i, peer := range o.peers {
		if err := send(peer, encoded); err != nil {
			failures[i] = err
			continue
		}
		succeeded++
	}
	if succeeded > 0 {
		return nil
	}
	for i, peer := range o.peers {
		failures[i] = fmt.Errorf("queue replication record for %s: %w", peer, failures[i])
	}
	return errors.Join(failures[:]...)
}

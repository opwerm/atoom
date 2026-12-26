package telegram

import "strconv"

// Kind is what a peer is.
type Kind int

// The kinds of a peer.
const (
	// User is a person or a bot.
	User Kind = iota + 1
	// Group is a basic group.
	Group
	// Channel is a channel or a supergroup.
	Channel
)

const (
	// maxID is the most a Bot API id may be in size: 52 significant bits (Bot API, "Chat").
	maxID = 1 << 52
	// channelBase is what the Bot API takes away from the bare id of a channel: it writes channel 5 as -1000000000005.
	channelBase = 1_000_000_000_000
)

// The two APIs write an id differently. The Bot API writes one signed number: a user's id as it is, a basic group's negated, and a
// channel's negated past -1000000000000. MTProto writes a kind and a bare number.

// ID is the Bot API's form of a peer. False is a kind or a bare id that has no such form.
func ID(kind Kind, bare int64) (int64, bool) {
	switch {
	case bare < 1:
		return 0, false
	case kind == User && bare <= maxID:
		return bare, true
	case kind == Group && bare < channelBase:
		return -bare, true
	case kind == Channel && bare <= maxID-channelBase:
		return -(channelBase + bare), true
	}
	return 0, false
}

// Peer is the kind and the bare id of a Bot API id.
func Peer(id int64) (kind Kind, bare int64, ok bool) {
	switch {
	case id > 0 && id <= maxID:
		return User, id, true
	case id < 0 && id > -channelBase:
		return Group, -id, true
	case id < -channelBase && id >= -maxID:
		return Channel, -id - channelBase, true
	}
	return 0, 0, false
}

// ParseChatID reads the id of a chat in the Bot API's form, written in the one way: decimal digits, with a "-" for a group or a
// channel, no leading zero and no space. A user name such as "@name" is not an id.
func ParseChatID(s string) (int64, bool) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || strconv.FormatInt(id, 10) != s {
		return 0, false
	}
	_, _, ok := Peer(id)
	return id, ok
}

// ParseUserID reads the id of a person or a bot.
func ParseUserID(s string) (int64, bool) {
	id, ok := ParseChatID(s)
	return id, ok && id > 0
}

package tg

import (
	"fmt"
	"strconv"

	"github.com/Vaib215/cute-apps/cute-disk/internal/remote"
)

// channelIDOffset is the offset Bot API adds to channel and supergroup IDs:
// a channel with MTProto ID c is -1000000000000 - c in the Bot API.
const channelIDOffset = 1_000_000_000_000

// channelIDFromChatID converts a Bot-API style chat ID (-100xxxxxxxxxx) to an
// MTProto channel ID.
func channelIDFromChatID(chatID int64) (int64, error) {
	if chatID > -channelIDOffset {
		return 0, fmt.Errorf("tg: chat id %d is not a channel id (want -100… Bot API form)", chatID)
	}
	id := -chatID - channelIDOffset
	if id <= 0 {
		return 0, fmt.Errorf("tg: chat id %d is not a channel id", chatID)
	}
	return id, nil
}

// chatIDFromChannelID is the inverse of channelIDFromChatID.
func chatIDFromChannelID(id int64) int64 { return -id - channelIDOffset }

// parseRef converts a Ref (decimal message ID) to a message ID.
func parseRef(ref remote.Ref) (int, error) {
	n, err := strconv.ParseInt(string(ref), 10, 32)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("tg: invalid ref %q", ref)
	}
	return int(n), nil
}

func formatRef(msgID int) remote.Ref { return remote.Ref(strconv.Itoa(msgID)) }

// batches splits ids into consecutive groups of at most n.
func batches(ids []int, n int) [][]int {
	var out [][]int
	for len(ids) > 0 {
		k := min(n, len(ids))
		out = append(out, ids[:k:k])
		ids = ids[k:]
	}
	return out
}

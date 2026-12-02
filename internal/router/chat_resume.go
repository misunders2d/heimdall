package router

import "github.com/misunders2d/heimdall/internal/store"

func liveOwnerChat(t *turn, row store.InboundRow) bool {
	return ownerLive(item{role: t.role, row: row}) && !row.MCPControl
}

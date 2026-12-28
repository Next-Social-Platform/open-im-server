package api

import (
	"slices"
	"testing"

	"github.com/openimsdk/protocol/constant"
	"github.com/openimsdk/protocol/sdkws"
)

func TestSplitReaders(t *testing.T) {
	members := []*sdkws.GroupMemberFullInfo{
		{UserID: "teacher", RoleLevel: constant.GroupOwner},
		{UserID: "admin", RoleLevel: constant.GroupAdmin},
		{UserID: "sender", RoleLevel: constant.GroupOrdinaryUsers},
		{UserID: "read", RoleLevel: constant.GroupOrdinaryUsers},
		{UserID: "unread", RoleLevel: constant.GroupOrdinaryUsers},
		{UserID: "late", RoleLevel: constant.GroupOrdinaryUsers, JoinTime: 200},
	}
	readSeqs := map[string]int64{"teacher": 10, "admin": 10, "sender": 10, "read": 10, "unread": 9, "late": 10}
	m := &sdkws.MsgData{SendID: "sender", Seq: 10, SendTime: 100}
	readers := []string{"teacher", "admin", "read"}

	tests := []struct {
		op         string
		wantRead   []string
		wantUnread []string
		canSee     bool
	}{
		{"sender", readers, []string{"unread"}, true},
		{"teacher", readers, []string{"unread"}, true},
		{"admin", readers, []string{"unread"}, true},
		{"read", readers, []string{}, false},
		{"unread", append(slices.Clone(readers), "unread"), []string{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.op, func(t *testing.T) {
			got := splitReaders(members, readSeqs, m, tt.op)
			if !slices.Equal(got.ReadUserIDs, tt.wantRead) || !slices.Equal(got.UnreadUserIDs, tt.wantUnread) || got.CanSeeUnread != tt.canSee {
				t.Errorf("got %+v, want read=%v unread=%v canSee=%v", got, tt.wantRead, tt.wantUnread, tt.canSee)
			}
		})
	}
}

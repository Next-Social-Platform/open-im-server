package api

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/openimsdk/open-im-server/v3/pkg/common/storage/cache/cachekey"
	"github.com/openimsdk/protocol/constant"
	"github.com/openimsdk/protocol/group"
	"github.com/openimsdk/protocol/msg"
	"github.com/openimsdk/protocol/sdkws"
	"github.com/openimsdk/tools/apiresp"
	"github.com/openimsdk/tools/errs"
	"github.com/openimsdk/tools/mcontext"
	redisv9 "github.com/redis/go-redis/v9"
)

// NSP: бүлэг чатын «хэн уншсан» — тоолох/жагсаах endpoint-ууд. Realtime хэсэг: internal/rpc/msg/nsp_group_read.go.
//
// Уншсан гишүүдийг бүлгийн бүх гишүүн, УНШААГҮЙ гишүүдийг зөвхөн мессежийн илгээгч ба бүлгийн
// эзэмшигч/админ харна (canSeeUnread=false бол unreadUserIDs үргэлж хоосон). Тоо (counts) зөвхөн өөрийн мессежид.
// «Уншсан» = гишүүний бүлэг дэх уншсан байрлал (hasReadSeq) >= мессежийн seq. Тусдаа хүснэгт хадгалахгүй:
// гишүүдийн уншсан байрлалыг Redis-ээс нэг pipeline-аар уншина, байхгүй бол msg RPC (Mongo) руу буцна.
// Мессеж илгээгдсэний дараа нэгдсэн гишүүн тоологдохгүй.
//
// POST /msg/nsp/get_group_read_counts  {"conversationID":"sg_…","seqs":[1,2]}
//   → {"memberCount":7,"counts":{"1":3,"2":0}}   // зөвхөн дуудагчийн өөрийн мессежүүд
// POST /msg/nsp/get_group_msg_readers  {"conversationID":"sg_…","seq":12}
//   → {"readUserIDs":["u1"],"unreadUserIDs":["u2"],"canSeeUnread":true}
//
// Бүлэг NSP_GROUP_READ_RECEIPT_MAX_MEMBERS-ээс (анхдагч 200, 0=унтраалттай) их гишүүнтэй бол
// ErrNoPermission буцаана — апп функцээ нууна.

const (
	nspGroupReadMaxSeqs       = 100
	nspGroupReadDefaultMax    = 200
	nspGroupReadFetchParallel = 16
)

var (
	nspGroupReadMaxOnce sync.Once
	nspGroupReadMax     int64
)

func nspGroupReadMaxMembers() int64 {
	nspGroupReadMaxOnce.Do(func() {
		nspGroupReadMax = nspGroupReadDefaultMax
		if v := strings.TrimSpace(os.Getenv("NSP_GROUP_READ_RECEIPT_MAX_MEMBERS")); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
				nspGroupReadMax = n
			}
		}
	})
	return nspGroupReadMax
}

type groupReadApi struct {
	rdb         redisv9.UniversalClient
	msgClient   msg.MsgClient
	groupClient group.GroupClient
}

type getGroupReadCountsReq struct {
	ConversationID string  `json:"conversationID" binding:"required"`
	Seqs           []int64 `json:"seqs" binding:"required"`
}

type getGroupReadCountsResp struct {
	MemberCount int             `json:"memberCount"`
	Counts      map[int64]int32 `json:"counts"`
}

type getGroupMsgReadersReq struct {
	ConversationID string `json:"conversationID" binding:"required"`
	Seq            int64  `json:"seq" binding:"required"`
}

type getGroupMsgReadersResp struct {
	ReadUserIDs   []string `json:"readUserIDs"`
	UnreadUserIDs []string `json:"unreadUserIDs"`
	CanSeeUnread  bool     `json:"canSeeUnread"`
}

// nspGroupReadCtx — асуусан мессежүүд, гишүүд, тэдний уншсан байрлал.
type nspGroupReadCtx struct {
	members  []*sdkws.GroupMemberFullInfo
	msgs     map[int64]*sdkws.MsgData // дуудагчид харагддаг, устгагдаагүй, системийн мэдэгдэл биш
	readSeqs map[string]int64
}

func (a *groupReadApi) load(ctx context.Context, conversationID string, seqs []int64) (*nspGroupReadCtx, error) {
	maxMembers := nspGroupReadMaxMembers()
	if maxMembers <= 0 {
		return nil, errs.ErrNoPermission.WrapMsg("group read receipts disabled")
	}
	if !strings.HasPrefix(conversationID, "sg_") {
		return nil, errs.ErrArgs.WrapMsg("not a group conversation")
	}
	if len(seqs) == 0 || len(seqs) > nspGroupReadMaxSeqs {
		return nil, errs.ErrArgs.WrapMsg("seqs count must be 1..100")
	}
	opUserID := mcontext.GetOpUserID(ctx)
	if opUserID == "" {
		return nil, errs.ErrNoPermission.WrapMsg("no op user")
	}
	groupID := strings.TrimPrefix(conversationID, "sg_")

	membersResp, err := a.groupClient.GetGroupMemberList(ctx, &group.GetGroupMemberListReq{
		GroupID:    groupID,
		Pagination: &sdkws.RequestPagination{PageNumber: 1, ShowNumber: int32(maxMembers) + 1},
	})
	if err != nil {
		return nil, err
	}
	if int64(membersResp.Total) > maxMembers {
		return nil, errs.ErrNoPermission.WrapMsg("group too large for read receipts")
	}
	isMember := false
	for _, mem := range membersResp.Members {
		if mem.UserID == opUserID {
			isMember = true
			break
		}
	}
	if !isMember {
		return nil, errs.ErrNoPermission.WrapMsg("not a group member")
	}

	seqResp, err := a.msgClient.GetSeqMessage(ctx, &msg.GetSeqMessageReq{
		UserID:        opUserID,
		Conversations: []*msg.ConversationSeqs{{ConversationID: conversationID, Seqs: seqs}},
	})
	if err != nil {
		return nil, err
	}
	msgs := make(map[int64]*sdkws.MsgData)
	if pull := seqResp.Msgs[conversationID]; pull != nil {
		for _, m := range pull.Msgs {
			if m != nil && m.ContentType < constant.NotificationBegin && m.Status != constant.MsgDeleted {
				msgs[m.Seq] = m
			}
		}
	}

	userIDs := make([]string, 0, len(membersResp.Members))
	for _, mem := range membersResp.Members {
		userIDs = append(userIDs, mem.UserID)
	}
	readSeqs, err := a.getReadSeqs(ctx, conversationID, userIDs)
	if err != nil {
		return nil, err
	}
	return &nspGroupReadCtx{members: membersResp.Members, msgs: msgs, readSeqs: readSeqs}, nil
}

// getReadSeqs — Redis-ээс (rockscache: hash "value") нэг pipeline-аар; олдоогүйг msg RPC-ээр.
func (a *groupReadApi) getReadSeqs(ctx context.Context, conversationID string, userIDs []string) (map[string]int64, error) {
	res := make(map[string]int64, len(userIDs))
	if len(userIDs) == 0 {
		return res, nil
	}
	pipe := a.rdb.Pipeline()
	cmds := make([]*redisv9.StringCmd, len(userIDs))
	for i, uid := range userIDs {
		cmds[i] = pipe.HGet(ctx, cachekey.GetSeqUserReadSeqKey(conversationID, uid), "value")
	}
	_, _ = pipe.Exec(ctx) // redis.Nil-ийг доор тус бүрд нь шалгана
	var missing []string
	for i, cmd := range cmds {
		v, err := cmd.Result()
		if err == nil && v != "" {
			if n, perr := strconv.ParseInt(strings.Trim(v, `"`), 10, 64); perr == nil {
				res[userIDs[i]] = n
				continue
			}
		}
		missing = append(missing, userIDs[i])
	}
	if len(missing) == 0 {
		return res, nil
	}
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		firstErr error
		sem      = make(chan struct{}, nspGroupReadFetchParallel)
	)
	for _, uid := range missing {
		wg.Add(1)
		sem <- struct{}{}
		go func(uid string) {
			defer wg.Done()
			defer func() { <-sem }()
			resp, err := a.msgClient.GetHasReadSeqs(ctx, &msg.GetHasReadSeqsReq{UserID: uid, ConversationIDs: []string{conversationID}})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			res[uid] = resp.MaxSeqs[conversationID]
		}(uid)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return res, nil
}

// joinedBefore — гишүүн мессеж илгээгдэхээс өмнө нэгдсэн эсэх (JoinTime, SendTime мс).
func joinedBefore(mem *sdkws.GroupMemberFullInfo, m *sdkws.MsgData) bool {
	return mem.JoinTime == 0 || m.SendTime == 0 || mem.JoinTime <= m.SendTime
}

func (a *groupReadApi) GetGroupReadCounts(c *gin.Context) {
	var req getGroupReadCountsReq
	if err := c.ShouldBindJSON(&req); err != nil {
		apiresp.GinError(c, errs.ErrArgs.WithDetail(err.Error()).Wrap())
		return
	}
	data, err := a.load(c, req.ConversationID, req.Seqs)
	if err != nil {
		apiresp.GinError(c, err)
		return
	}
	opUserID := mcontext.GetOpUserID(c)
	counts := make(map[int64]int32, len(data.msgs))
	for seq, m := range data.msgs {
		if m.SendID != opUserID {
			continue
		}
		var n int32
		for _, mem := range data.members {
			if mem.UserID == opUserID || !joinedBefore(mem, m) {
				continue
			}
			if data.readSeqs[mem.UserID] >= seq {
				n++
			}
		}
		counts[seq] = n
	}
	apiresp.GinSuccess(c, &getGroupReadCountsResp{MemberCount: len(data.members), Counts: counts})
}

func (a *groupReadApi) GetGroupMsgReaders(c *gin.Context) {
	var req getGroupMsgReadersReq
	if err := c.ShouldBindJSON(&req); err != nil {
		apiresp.GinError(c, errs.ErrArgs.WithDetail(err.Error()).Wrap())
		return
	}
	data, err := a.load(c, req.ConversationID, []int64{req.Seq})
	if err != nil {
		apiresp.GinError(c, err)
		return
	}
	m := data.msgs[req.Seq]
	if m == nil {
		// ErrNoPermission биш: апп түүнийг «энэ бүлэгт функц унтраалттай» гэж ойлгоно.
		apiresp.GinError(c, errs.ErrRecordNotFound.WrapMsg("message not found"))
		return
	}
	apiresp.GinSuccess(c, splitReaders(data.members, data.readSeqs, m, mcontext.GetOpUserID(c)))
}

// splitReaders — мессежийг уншсан/уншаагүй гишүүд. Илгээгч өөрөө аль ч жагсаалтад орохгүй; дуудагч
// мессежийг харж байгаа тул уншсанд тооцогдоно. Уншаагүйг зөвхөн илгээгч, бүлгийн эзэмшигч/админд буцаана.
func splitReaders(members []*sdkws.GroupMemberFullInfo, readSeqs map[string]int64, m *sdkws.MsgData, opUserID string) *getGroupMsgReadersResp {
	resp := &getGroupMsgReadersResp{ReadUserIDs: []string{}, UnreadUserIDs: []string{}, CanSeeUnread: m.SendID == opUserID}
	for _, mem := range members {
		if mem.UserID == opUserID && mem.RoleLevel >= constant.GroupAdmin {
			resp.CanSeeUnread = true
		}
		if mem.UserID == m.SendID || !joinedBefore(mem, m) {
			continue
		}
		if mem.UserID == opUserID || readSeqs[mem.UserID] >= m.Seq {
			resp.ReadUserIDs = append(resp.ReadUserIDs, mem.UserID)
		} else {
			resp.UnreadUserIDs = append(resp.UnreadUserIDs, mem.UserID)
		}
	}
	if !resp.CanSeeUnread {
		resp.UnreadUserIDs = []string{}
	}
	return resp
}

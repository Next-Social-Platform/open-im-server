package msg

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openimsdk/open-im-server/v3/pkg/notification"
	"github.com/openimsdk/protocol/constant"
	"github.com/openimsdk/protocol/sdkws"
	"github.com/openimsdk/tools/log"
	"github.com/openimsdk/tools/mcontext"
)

// NSP: бүлэг чатын «хэн уншсан» — realtime хэсэг.
//
// Гишүүн бүлэг чатаа уншихад (MarkConversationAsRead) шинээр уншсан хэсгийн мессеж илгээгч бүрд
// HasReadReceipt (2200) мэдэгдэл явуулна:
//   - sendID = уншигч, recvID = мессеж илгээгч, sessionType = SingleChat,
//     tips.ConversationID = бүлгийн conversation (sg_…), tips.Seqs = илгээгчийн уншигдсан мессежүүдийн seq.
//   - Зөвхөн онлайн (хадгалахгүй, push/уншаагүй тоо/чатын жагсаалт өөрчлөхгүй) — WithNspOnlineOnly.
//   - 2 секундийн цонхонд нэгтгэнэ: нэг (илгээгч, чат, уншигч) хосод нэг л мэдэгдэл.
//
// Хуучин SDK: MarkAsReadUserID != өөрөө ба conversation нь бүлэг тул юу ч хийхгүй (read_drawing.go).
// Тоолох/жагсаах нь API-ийн /msg/nsp/get_group_read_counts, /msg/nsp/get_group_msg_readers.

const (
	nspGroupReadEnv          = "NSP_GROUP_READ_RECEIPT_MAX_MEMBERS"
	nspGroupReadDefaultMax   = 200
	nspGroupReadFlushDelay   = 2 * time.Second
	nspGroupReadMaxSeqWindow = 100 // нэг уншилтад хамгийн сүүлийн 100 seq-ийг л шалгана
)

var (
	nspGroupReadMaxOnce sync.Once
	nspGroupReadMax     int64
)

// NspGroupReadMaxMembers — 0 бол функц унтраалттай.
func NspGroupReadMaxMembers() int64 {
	nspGroupReadMaxOnce.Do(func() {
		nspGroupReadMax = nspGroupReadDefaultMax
		if v := strings.TrimSpace(os.Getenv(nspGroupReadEnv)); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
				nspGroupReadMax = n
			}
		}
	})
	return nspGroupReadMax
}

type nspReadKey struct {
	sender         string
	conversationID string
	reader         string
}

type nspReadEntry struct {
	seqs       map[int64]struct{}
	hasReadSeq int64
}

type nspGroupReadBatcher struct {
	mu        sync.Mutex
	pending   map[nspReadKey]*nspReadEntry
	scheduled bool
	send      func(ctx context.Context, key nspReadKey, seqs []int64, hasReadSeq int64)
}

func (b *nspGroupReadBatcher) add(key nspReadKey, seqs []int64, hasReadSeq int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending == nil {
		b.pending = make(map[nspReadKey]*nspReadEntry)
	}
	e := b.pending[key]
	if e == nil {
		e = &nspReadEntry{seqs: make(map[int64]struct{})}
		b.pending[key] = e
	}
	for _, s := range seqs {
		e.seqs[s] = struct{}{}
	}
	if hasReadSeq > e.hasReadSeq {
		e.hasReadSeq = hasReadSeq
	}
	if !b.scheduled {
		b.scheduled = true
		time.AfterFunc(nspGroupReadFlushDelay, b.flush)
	}
}

func (b *nspGroupReadBatcher) flush() {
	b.mu.Lock()
	pending := b.pending
	b.pending = nil
	b.scheduled = false
	b.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	ctx := mcontext.SetOperationID(context.Background(), fmt.Sprintf("nsp_group_read_%d", time.Now().UnixMilli()))
	for key, e := range pending {
		seqs := make([]int64, 0, len(e.seqs))
		for s := range e.seqs {
			seqs = append(seqs, s)
		}
		sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
		b.send(ctx, key, seqs, e.hasReadSeq)
	}
}

func (m *msgServer) initNspGroupRead() {
	m.nspGroupRead = &nspGroupReadBatcher{
		send: func(ctx context.Context, key nspReadKey, seqs []int64, hasReadSeq int64) {
			tips := &sdkws.MarkAsReadTips{
				MarkAsReadUserID: key.reader,
				ConversationID:   key.conversationID,
				Seqs:             seqs,
				HasReadSeq:       hasReadSeq,
			}
			m.notificationSender.NotificationWithSessionType(ctx, key.reader, key.sender,
				constant.HasReadReceipt, constant.SingleChatType, tips, notification.WithNspOnlineOnly())
		},
	}
}

// nspOnGroupRead — уншигчийн уншсан байрлал oldSeq → newSeq болж ахисны дараа дуудагдана.
// Хариу хүлээхгүй (goroutine), алдааг зөвхөн логлоно — уншсан тэмдэглэгээг саатуулахгүй.
func (m *msgServer) nspOnGroupRead(ctx context.Context, conversationID, readerID string, oldSeq, newSeq int64) {
	maxMembers := NspGroupReadMaxMembers()
	if maxMembers <= 0 || newSeq <= oldSeq || m.nspGroupRead == nil || !strings.HasPrefix(conversationID, "sg_") {
		return
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.ZError(ctx, "nspOnGroupRead panic", fmt.Errorf("%v", r), "conversationID", conversationID)
			}
		}()
		groupID := strings.TrimPrefix(conversationID, "sg_")
		info, err := m.GroupLocalCache.GetGroupInfo(ctx, groupID)
		if err != nil {
			log.ZWarn(ctx, "nspOnGroupRead GetGroupInfo", err, "groupID", groupID)
			return
		}
		if int64(info.MemberCount) > maxMembers {
			return
		}
		begin := oldSeq + 1
		if newSeq-begin+1 > nspGroupReadMaxSeqWindow {
			begin = newSeq - nspGroupReadMaxSeqWindow + 1
		}
		seqs := make([]int64, 0, newSeq-begin+1)
		for s := begin; s <= newSeq; s++ {
			seqs = append(seqs, s)
		}
		_, _, msgs, err := m.MsgDatabase.GetMsgBySeqs(ctx, readerID, conversationID, seqs)
		if err != nil {
			log.ZWarn(ctx, "nspOnGroupRead GetMsgBySeqs", err, "conversationID", conversationID)
			return
		}
		bySender := make(map[string][]int64)
		for _, msg := range msgs {
			if msg == nil || msg.SendID == "" || msg.SendID == readerID {
				continue
			}
			// Системийн мэдэгдэл (1000+) биш, жинхэнэ мессеж л тоологдоно.
			if msg.ContentType >= constant.NotificationBegin || msg.Status == constant.MsgDeleted {
				continue
			}
			bySender[msg.SendID] = append(bySender[msg.SendID], msg.Seq)
		}
		for sender, ss := range bySender {
			m.nspGroupRead.add(nspReadKey{sender: sender, conversationID: conversationID, reader: readerID}, ss, newSeq)
		}
	}()
}

package main

import (
	"log"
	"strings"
	"time"

	"github.com/mcheiyue/workbuddy-cpa/internal/wbauth"
)

func (t *opsTicker) requestQuotaRefresh() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.started {
		select {
		case t.quotaWake <- struct{}{}:
		default:
		}
	}
}

func (t *opsTicker) runQuotaRefresh() {
	defer t.wg.Done()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-t.stopCh:
			return
		case <-timer.C:
		case <-t.quotaWake:
		}
		timer.Reset(t.refreshActiveQuotaSnapshots())
	}
}

// 调度刷新只更新内存，不写手动/每日流水，也不改账号状态。
func (t *opsTicker) refreshActiveQuotaSnapshots() time.Duration {
	wanted, wait := globalSchedulerState.dueActiveCreditsRefresh()
	if len(wanted) == 0 {
		return wait
	}
	for _, file := range t.accountFiles() {
		select {
		case <-t.stopCh:
			return 0
		default:
		}
		id := strings.TrimSpace(file.ID)
		if !wanted[id] || deadSessions.isDisabled(file.AuthIndex) {
			continue
		}
		acct, ok := t.readAccount(file)
		if !ok {
			continue
		}
		delete(wanted, id)
		client, err := t.httpClient(acct.callbackID)
		if err == nil {
			var remain int64
			remain, _, _, _, err = resourceSummary(client, acct.realm, acct.cred)
			globalSchedulerState.finishCreditsRefresh(id, remain, err)
		}
		if err != nil {
			log.Printf("[wbops] task=quota-refresh auth=%s err=%s", acct.authIndex, quotaErrorMask(err))
		}
	}
	return 0 // 依据实际完成时间重算最近一次到期时间。
}

// runQuotaSnapshot 每日余额快照（global-only；CN 的快照挂在 checkin 成功路径）。
// 写入 credits-ledger ticker 行，让 global 的每日 +30 活跃奖（官方限时每日活跃奖励，
// 次日发放）在 WebUI 流水表留下可观察的日阶梯；上游失败记 FAIL、不写脏快照。
func (t *opsTicker) runQuotaSnapshot(acct accountInfo) {
	var qErr error
	defer func() {
		recover() // ticker never panics
		t.finishTask("quota", acct.authIndex, qErr)
	}()
	client, err := t.httpClient(acct.callbackID)
	if err != nil {
		qErr = err
		return
	}
	cred, err := t.freshCred(acct)
	if err != nil {
		qErr = err
		return
	}
	remain, _, _, _, qerr := resourceSummary(client, wbauth.ResolveRealm(cred.Realm, cred.Domain), cred)
	if qerr != nil {
		qErr = qerr
		return
	}
	recordCreditsObservation(acct.authID, acct.authIndex, remain, "ticker", t.now())
}

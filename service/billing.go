package service

import (
	"fmt"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

const (
	BillingSourceWallet       = "wallet"
	BillingSourceSubscription = "subscription"
)

func resetUserQuotaSnapshot(relayInfo *relaycommon.RelayInfo) {
	if relayInfo == nil {
		return
	}
	quota := int64(relayInfo.UserQuota)
	relayInfo.UserQuotaBefore = &quota
	relayInfo.UserQuotaAfter = &quota
}

// applyUserQuotaSnapshotDelta records a wallet balance change. delta is the
// signed change to the remaining quota, so deductions are negative.
func applyUserQuotaSnapshotDelta(relayInfo *relaycommon.RelayInfo, delta int) {
	if relayInfo == nil {
		return
	}
	if relayInfo.UserQuotaBefore == nil {
		before := int64(relayInfo.UserQuota)
		relayInfo.UserQuotaBefore = &before
	}
	relayInfo.UserQuota += delta
	after := int64(relayInfo.UserQuota)
	relayInfo.UserQuotaAfter = &after
}

// EnsureCreditSnapshot freezes the user's active credit round before a real charge is logged.
// It is safe to call from both the pre-consume and legacy MJ proxy paths.
func EnsureCreditSnapshot(c *gin.Context, relayInfo *relaycommon.RelayInfo) {
	if relayInfo == nil {
		return
	}
	if relayInfo.CreditSnapshotCaptureFailed {
		if c != nil {
			c.Set(common.CreditSnapshotCaptureFailedContextKey, true)
		}
		return
	}
	if relayInfo.CreditSnapshotCaptured {
		if c != nil {
			if _, ok := c.Get(common.CreditSnapshotContextKey); !ok {
				c.Set(common.CreditSnapshotContextKey, relaycommon.CreditSnapshot{
					CycleNo: relayInfo.CreditCycleNo, Credited: relayInfo.CreditedAtStart,
				})
			}
		}
		return
	}
	if relayInfo.CreditCycleNo > 0 || relayInfo.CreditedAtStart {
		relayInfo.CreditSnapshotCaptured = true
		if c != nil {
			c.Set(common.CreditSnapshotContextKey, relaycommon.CreditSnapshot{
				CycleNo: relayInfo.CreditCycleNo, Credited: relayInfo.CreditedAtStart,
			})
		}
		return
	}
	if c != nil {
		if value, ok := c.Get(common.CreditSnapshotCaptureFailedContextKey); ok {
			if failed, ok := value.(bool); ok && failed {
				relayInfo.CreditSnapshotCaptureFailed = true
				return
			}
		}
		if value, ok := c.Get(common.CreditSnapshotContextKey); ok {
			if snapshot, ok := value.(relaycommon.CreditSnapshot); ok {
				relayInfo.CreditCycleNo = snapshot.CycleNo
				relayInfo.CreditedAtStart = snapshot.Credited
				relayInfo.CreditSnapshotCaptured = true
				return
			}
		}
	}
	cycleNo, credited, err := model.GetActiveCreditSnapshot(relayInfo.UserId)
	if err != nil {
		relayInfo.CreditSnapshotCaptureFailed = true
		if c != nil {
			c.Set(common.CreditSnapshotCaptureFailedContextKey, true)
		}
		common.SysError(fmt.Sprintf("CREDIT_SNAPSHOT_CAPTURE_FAILED: unable to capture credit snapshot for user %d: %s", relayInfo.UserId, err.Error()))
		return
	}
	snapshot := relaycommon.CreditSnapshot{CycleNo: cycleNo, Credited: credited}
	relayInfo.CreditCycleNo = cycleNo
	relayInfo.CreditedAtStart = credited
	relayInfo.CreditSnapshotCaptured = true
	if c != nil {
		c.Set(common.CreditSnapshotContextKey, snapshot)
	}
}

// PreConsumeBilling 根据用户计费偏好创建 BillingSession 并执行预扣费。
// 会话存储在 relayInfo.Billing 上，供后续 Settle / Refund 使用。
func PreConsumeBilling(c *gin.Context, preConsumedQuota int, relayInfo *relaycommon.RelayInfo) *types.NewAPIError {
	if relayInfo != nil && relayInfo.QuotaClamp != nil {
		return types.NewErrorWithStatusCode(
			relayInfo.QuotaClamp,
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if preConsumedQuota < 0 {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("pre-consume quota cannot be negative: %d", preConsumedQuota),
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if relayInfo != nil {
		EnsureCreditSnapshot(c, relayInfo)
	}
	session, apiErr := NewBillingSession(c, relayInfo, preConsumedQuota)
	if apiErr != nil {
		return apiErr
	}
	relayInfo.Billing = session
	if relayInfo.GroupRatioResolved {
		ratio := relayInfo.PriceData.GroupRatioInfo.GroupRatio
		relayInfo.PreConsumedGroupRatio = &ratio
	}
	return nil
}

// ---------------------------------------------------------------------------
// SettleBilling — 后结算辅助函数
// ---------------------------------------------------------------------------

// SettleBilling 执行计费结算。如果 RelayInfo 上有 BillingSession 则通过 session 结算，
// 否则回退到旧的 PostConsumeQuota 路径（兼容按次计费等场景）。
// ReserveTaskQuota 补齐切换分组后的任务预扣，资金不足时不上送。
func ReserveTaskQuota(info *relaycommon.RelayInfo) *types.NewAPIError {
	if info.QuotaClamp != nil {
		return types.NewErrorWithStatusCode(info.QuotaClamp, types.ErrorCodeModelPriceError,
			http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	session, ok := info.Billing.(*BillingSession)
	if !ok {
		return types.NewError(fmt.Errorf("task billing session is unavailable"), types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}
	if err := session.Reserve(info.PriceData.Quota); err != nil {
		return reserveError(err)
	}
	return nil
}

func SettleBilling(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, actualQuota int) error {
	if relayInfo.GroupRatioResolved {
		ratio := relayInfo.PriceData.GroupRatioInfo.GroupRatio
		if snapshot := relayInfo.TieredBillingSnapshot; snapshot != nil {
			ratio = snapshot.GroupRatio
		}
		relayInfo.SettlementGroupRatio = &ratio
	}
	if relayInfo.Billing != nil {
		preConsumed := relayInfo.Billing.GetPreConsumedQuota()
		delta := actualQuota - preConsumed

		if delta > 0 {
			logger.LogInfo(ctx, fmt.Sprintf("预扣费后补扣费：%s（实际消耗：%s，预扣费：%s）",
				logger.FormatQuota(delta),
				logger.FormatQuota(actualQuota),
				logger.FormatQuota(preConsumed),
			))
		} else if delta < 0 {
			logger.LogInfo(ctx, fmt.Sprintf("预扣费后返还扣费：%s（实际消耗：%s，预扣费：%s）",
				logger.FormatQuota(-delta),
				logger.FormatQuota(actualQuota),
				logger.FormatQuota(preConsumed),
			))
		} else {
			logger.LogInfo(ctx, fmt.Sprintf("预扣费与实际消耗一致，无需调整：%s（按次计费）",
				logger.FormatQuota(actualQuota),
			))
		}

		if err := relayInfo.Billing.Settle(actualQuota); err != nil {
			return err
		}

		// 发送额度通知（订阅计费使用订阅剩余额度）
		if actualQuota != 0 {
			if relayInfo.BillingSource == BillingSourceSubscription {
				checkAndSendSubscriptionQuotaNotify(relayInfo)
			} else {
				checkAndSendQuotaNotify(relayInfo, actualQuota-preConsumed, preConsumed)
			}
		}
		return nil
	}

	// 回退：无 BillingSession 时使用旧路径
	quotaDelta := actualQuota - relayInfo.FinalPreConsumedQuota
	if quotaDelta != 0 {
		return PostConsumeQuota(relayInfo, quotaDelta, relayInfo.FinalPreConsumedQuota, true)
	}
	resetUserQuotaSnapshot(relayInfo)
	return nil
}

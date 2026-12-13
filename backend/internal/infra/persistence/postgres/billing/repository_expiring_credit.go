package billing

import (
	"context"
	"strings"
	"time"

	domainbilling "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/domain/billing"
	model "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/persistence/models"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// GrantExpiringCredit 发放一笔独立到期的限时额度，并同步增加账户总余额。
func (r *Repo) GrantExpiringCredit(
	ctx context.Context,
	userID uint,
	amountNanousd int64,
	expiresAt time.Time,
	createdByUserID uint,
	refNo string,
	description string,
) (*domainbilling.ExpiringCredit, *domainbilling.BillingAccount, error) {
	if userID == 0 || amountNanousd <= 0 || !expiresAt.After(time.Now()) {
		return nil, nil, repository.ErrInvalidInput
	}
	var creditResult domainbilling.ExpiringCredit
	var accountResult domainbilling.BillingAccount
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		account, err := getOrCreateBillingAccountForUpdate(tx, userID)
		if err != nil {
			return err
		}
		if _, err = expireDueExpiringCreditsForAccount(tx, account, time.Now()); err != nil {
			return err
		}
		credit := model.ExpiringCredit{
			AccountID:        account.ID,
			UserID:           userID,
			OriginalNanousd:  amountNanousd,
			RemainingNanousd: amountNanousd,
			Status:           domainbilling.ExpiringCreditStatusActive,
			ExpiresAt:        expiresAt,
			CreatedByUserID:  createdByUserID,
			RefNo:            strings.TrimSpace(refNo),
			Description:      firstNonEmpty(strings.TrimSpace(description), "管理员发放限时额度"),
		}
		if err = tx.Create(&credit).Error; err != nil {
			return translateError(err)
		}
		account.BalanceNanousd += amountNanousd
		account.Currency = "USD"
		account.Status = "active"
		if err = tx.Model(account).Updates(map[string]interface{}{
			"balance_nanousd": account.BalanceNanousd,
			"currency":        account.Currency,
			"status":          account.Status,
		}).Error; err != nil {
			return translateError(err)
		}
		transaction := model.BalanceTransaction{
			AccountID:           account.ID,
			UserID:              userID,
			Type:                domainbilling.BalanceTransactionTypeExpiringCreditGrant,
			AmountNanousd:       amountNanousd,
			BalanceAfterNanousd: account.BalanceNanousd,
			RefType:             "expiring_credit",
			RefID:               credit.ID,
			RefNo:               credit.RefNo,
			Description:         credit.Description,
		}
		if err = tx.Create(&transaction).Error; err != nil {
			return translateError(err)
		}
		creditResult = toDomainExpiringCredit(credit)
		accountResult = toDomainBillingAccount(*account)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return &creditResult, &accountResult, nil
}

// ExpireDueExpiringCredits 回收已到期批次的剩余额度。
func (r *Repo) ExpireDueExpiringCredits(ctx context.Context, now time.Time, limit int) (int64, error) {
	if now.IsZero() {
		now = time.Now()
	}
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	dueRows := make([]struct {
		UserID uint
	}, 0, limit)
	if err := r.db.WithContext(ctx).Model(&model.ExpiringCredit{}).
		Select("user_id").
		Where("status = ? AND remaining_nanousd > 0 AND expires_at <= ?", domainbilling.ExpiringCreditStatusActive, now).
		Order("expires_at ASC, id ASC").
		Limit(limit).
		Find(&dueRows).Error; err != nil {
		return 0, translateError(err)
	}
	userIDs := make([]uint, 0, len(dueRows))
	seenUserIDs := make(map[uint]struct{}, len(dueRows))
	for _, row := range dueRows {
		if row.UserID == 0 {
			continue
		}
		if _, exists := seenUserIDs[row.UserID]; exists {
			continue
		}
		seenUserIDs[row.UserID] = struct{}{}
		userIDs = append(userIDs, row.UserID)
	}
	var expiredCount int64
	for _, userID := range userIDs {
		err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			account, err := getOrCreateBillingAccountForUpdate(tx, userID)
			if err != nil {
				return err
			}
			count, err := expireDueExpiringCreditsForAccount(tx, account, now)
			expiredCount += count
			return err
		})
		if err != nil {
			return expiredCount, err
		}
	}
	return expiredCount, nil
}

func expireDueExpiringCreditsForAccount(tx *gorm.DB, account *model.BillingAccount, now time.Time) (int64, error) {
	if account == nil || account.UserID == 0 {
		return 0, repository.ErrInvalidInput
	}
	credits := make([]model.ExpiringCredit, 0)
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("user_id = ? AND status = ? AND remaining_nanousd > 0 AND expires_at <= ?", account.UserID, domainbilling.ExpiringCreditStatusActive, now).
		Order("expires_at ASC, id ASC").
		Find(&credits).Error; err != nil {
		return 0, translateError(err)
	}
	for index := range credits {
		credit := &credits[index]
		deduction := credit.RemainingNanousd
		if deduction > account.BalanceNanousd {
			deduction = account.BalanceNanousd
		}
		if deduction < 0 {
			deduction = 0
		}
		account.BalanceNanousd -= deduction
		if err := tx.Model(credit).Updates(map[string]interface{}{
			"remaining_nanousd": 0,
			"status":            domainbilling.ExpiringCreditStatusExpired,
			"expired_at":        now,
		}).Error; err != nil {
			return 0, translateError(err)
		}
		if deduction > 0 {
			transaction := model.BalanceTransaction{
				AccountID:           account.ID,
				UserID:              account.UserID,
				Type:                domainbilling.BalanceTransactionTypeExpiringCreditExpire,
				AmountNanousd:       -deduction,
				BalanceAfterNanousd: account.BalanceNanousd,
				RefType:             "expiring_credit",
				RefID:               credit.ID,
				RefNo:               credit.RefNo,
				Description:         "限时额度到期回收",
			}
			if err := tx.Create(&transaction).Error; err != nil {
				return 0, translateError(err)
			}
		}
	}
	if len(credits) > 0 {
		if err := tx.Model(account).Update("balance_nanousd", account.BalanceNanousd).Error; err != nil {
			return 0, translateError(err)
		}
	}
	return int64(len(credits)), nil
}

// reduceActiveExpiringCredits 按最早到期优先减少批次剩余值；账户余额由调用方统一变更。
func reduceActiveExpiringCredits(tx *gorm.DB, userID uint, amountNanousd int64, now time.Time, exhaustedStatus string) error {
	if userID == 0 || amountNanousd <= 0 {
		return nil
	}
	credits := make([]model.ExpiringCredit, 0)
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("user_id = ? AND status = ? AND remaining_nanousd > 0 AND expires_at > ?", userID, domainbilling.ExpiringCreditStatusActive, now).
		Order("expires_at ASC, id ASC").
		Find(&credits).Error; err != nil {
		return translateError(err)
	}
	remaining := amountNanousd
	for index := range credits {
		if remaining <= 0 {
			break
		}
		credit := &credits[index]
		used := credit.RemainingNanousd
		if used > remaining {
			used = remaining
		}
		next := credit.RemainingNanousd - used
		updates := map[string]interface{}{"remaining_nanousd": next}
		if next == 0 {
			updates["status"] = exhaustedStatus
			if exhaustedStatus == domainbilling.ExpiringCreditStatusConsumed {
				updates["consumed_at"] = now
			}
		}
		if err := tx.Model(credit).Updates(updates).Error; err != nil {
			return translateError(err)
		}
		remaining -= used
	}
	return nil
}

func toDomainExpiringCredit(item model.ExpiringCredit) domainbilling.ExpiringCredit {
	return domainbilling.ExpiringCredit{
		ID:               item.ID,
		AccountID:        item.AccountID,
		UserID:           item.UserID,
		OriginalNanousd:  item.OriginalNanousd,
		RemainingNanousd: item.RemainingNanousd,
		Status:           item.Status,
		ExpiresAt:        item.ExpiresAt,
		ConsumedAt:       item.ConsumedAt,
		ExpiredAt:        item.ExpiredAt,
		CreatedByUserID:  item.CreatedByUserID,
		RefNo:            item.RefNo,
		Description:      item.Description,
		CreatedAt:        item.CreatedAt,
		UpdatedAt:        item.UpdatedAt,
	}
}

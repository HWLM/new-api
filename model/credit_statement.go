package model

// CreditStatementRound 客户自助账期：某一授信轮（cycle_no）的汇总。
type CreditStatementRound struct {
	CycleNo     int     `json:"cycle_no"`
	Credit      float64 `json:"credit"`
	Repayment   float64 `json:"repayment"`
	Outstanding float64 `json:"outstanding"`
	Settled     bool    `json:"settled"`
}

type creditStatementRow struct {
	CycleNo     int
	Credit      float64
	Repayment   float64
	SettleCount int64
	CreditCount int64
}

// GetCreditStatement 按轮次汇总指定用户本人的授信账期（只读一次聚合查询）。
// 口径与管理员端一致：credit=Σtype1 amount（含负冲回，即净授信）；
// repayment=Σtype2 COALESCE(applied_amount, amount)（核销口径）；
// outstanding=credit-repayment，小于 0 时钳制为 0（口径B）；
// settled=该轮存在 type=3 结清事件；history=有效轮（cycle_no>0）按 cycle_no 升序（过滤 cycle_no=0 历史补录）；
// current=未结清（无 type3 结清事件）且 outstanding>0 且 cycle_no>0 的最大轮，无则 nil
// （超回未结清轮 outstanding 钳 0，不进 current，保留在 history，与管理员端一致）；
// has_any=存在任意 type=1 授信行（含 cycle_no=0）。
func GetCreditStatement(userId int) (current *CreditStatementRound, history []CreditStatementRound, hasAny bool, err error) {
	var rows []creditStatementRow
	if err = DB.Model(&CreditRecord{}).
		Where("user_id = ?", userId).
		Select("cycle_no, "+
			"COALESCE(SUM(CASE WHEN type = ? THEN amount ELSE 0 END), 0) AS credit, "+
			"COALESCE(SUM(CASE WHEN type = ? THEN COALESCE(applied_amount, amount) ELSE 0 END), 0) AS repayment, "+
			"SUM(CASE WHEN type = ? THEN 1 ELSE 0 END) AS settle_count, "+
			"SUM(CASE WHEN type = ? THEN 1 ELSE 0 END) AS credit_count",
			CreditRecordTypeCredit, CreditRecordTypeRepayment, CreditRecordTypeSettle, CreditRecordTypeCredit).
		Group("cycle_no").Order("cycle_no ASC").Scan(&rows).Error; err != nil {
		return nil, nil, false, err
	}
	history = make([]CreditStatementRound, 0, len(rows))
	for _, row := range rows {
		if row.CreditCount > 0 {
			hasAny = true
		}
		// 历史补录行（cycle_no=0）不计入账期列表与当前轮。
		if row.CycleNo == 0 {
			continue
		}
		round := CreditStatementRound{
			CycleNo:   row.CycleNo,
			Credit:    row.Credit,
			Repayment: row.Repayment,
			Settled:   row.SettleCount > 0,
		}
		round.Outstanding = round.Credit - round.Repayment
		if round.Outstanding < 0 {
			round.Outstanding = 0
		}
		history = append(history, round)
		if round.CycleNo > 0 && !round.Settled && round.Outstanding > 0 {
			current = &round
		}
	}
	return current, history, hasAny, nil
}

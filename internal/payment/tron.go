package payment

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"time"
)

// USDT TRC20 合约地址（TRON 主网）
const USDTContract = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

// TronTransfer TRC20 转账记录
type TronTransfer struct {
	TxHash         string  `json:"transaction_id"`
	From           string  `json:"from"`
	To             string  `json:"to"`
	Value          string  `json:"value"`          // 原始值（含6位小数）
	BlockTimestamp int64   `json:"block_timestamp"` // 毫秒
	Amount         float64 // 转换后的 USDT 金额
}

// VerifiedPayment 已验证的付款
type VerifiedPayment struct {
	TxHash      string
	FromAddress string
	PayAmount   float64
	OrderNo     string // 匹配到的订单号（后三位）
}

// Verifier TRON 支付验证器
type Verifier struct {
	usdtAddress string // 收款 USDT 地址
	apiBase     string
	client      *http.Client
}

// NewVerifier 创建验证器
func NewVerifier(usdtAddress string) *Verifier {
	return &Verifier{
		usdtAddress: usdtAddress,
		apiBase:     "https://api.trongrid.io",
		client:      &http.Client{Timeout: 15 * time.Second},
	}
}

// PollTransfers 轮询最近的 TRC20 转账记录
// sinceTimestamp: 只查询此时间之后的交易（毫秒时间戳）
func (v *Verifier) PollTransfers(sinceTimestamp int64) ([]TronTransfer, error) {
	// 默认查最近5分钟
	if sinceTimestamp == 0 {
		sinceTimestamp = time.Now().Add(-5 * time.Minute).UnixMilli()
	}

	url := fmt.Sprintf(
		"%s/v1/accounts/%s/transactions/trc20?contract_address=%s&only_confirmed=true&min_timestamp=%d&limit=50&order_by=block_timestamp,asc",
		v.apiBase, v.usdtAddress, USDTContract, sinceTimestamp,
	)

	resp, err := v.client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("TronGrid 请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("TronGrid 返回 %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		Data []struct {
			TxHash         string `json:"transaction_id"`
			From           string `json:"from"`
			To             string `json:"to"`
			Value          string `json:"value"`
			BlockTimestamp int64  `json:"block_timestamp"`
		} `json:"data"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("解析 TronGrid 响应失败: %w", err)
	}

	var transfers []TronTransfer
	for _, t := range result.Data {
		raw, err := strconv.ParseFloat(t.Value, 64)
		if err != nil {
			continue
		}
		amount := raw / 1e6 // USDT 6 decimals

		transfers = append(transfers, TronTransfer{
			TxHash:         t.TxHash,
			From:           t.From,
			To:             t.To,
			Value:          t.Value,
			BlockTimestamp: t.BlockTimestamp,
			Amount:         amount,
		})
	}

	return transfers, nil
}

// MatchOrder 从转账中匹配订单（通过小数后三位）
// 返回匹配到的付款列表
func MatchOrder(transfers []TronTransfer, pendingAmounts map[float64]string) []VerifiedPayment {
	var matched []VerifiedPayment

	for _, t := range transfers {
		// 提取小数后三位作为订单号
		orderNo := ExtractOrderNo(t.Amount)
		if orderNo == "" {
			continue
		}

		// 精确匹配：金额要完全等于某个 pending 订单
		for payAmount, existingOrderNo := range pendingAmounts {
			if math.Abs(t.Amount-payAmount) < 0.0001 {
				// 金额匹配且订单号一致
				if orderNo == existingOrderNo {
					matched = append(matched, VerifiedPayment{
						TxHash:      t.TxHash,
						FromAddress: t.From,
						PayAmount:   t.Amount,
						OrderNo:     orderNo,
					})
					log.Printf("[Payment] 匹配订单 #%s: %s → %.3f USDT (tx: %s)\n",
						orderNo, t.From[:10], t.Amount, t.TxHash[:16])
				}
			}
		}
	}

	return matched
}

// ExtractOrderNo 从 USDT 金额中提取后三位作为订单号
// 例如 15.005 → "005"
func ExtractOrderNo(amount float64) string {
	// 取小数后三位
	frac := amount - math.Floor(amount)
	orderNo := int(math.Round(frac * 1000))
	if orderNo < 0 || orderNo > 999 {
		return ""
	}
	// 如果 orderNo < 10，说明小数后只有一位有效数字，不太可能
	return fmt.Sprintf("%03d", orderNo)
}

// GeneratePayAmount 根据订单号和基准金额生成支付金额
// 例如 baseAmount=15, orderNo="005" → 15.005
func GeneratePayAmount(baseAmount float64, orderNo string) float64 {
	n := 0
	fmt.Sscanf(orderNo, "%d", &n)
	return baseAmount + float64(n)/1000.0
}

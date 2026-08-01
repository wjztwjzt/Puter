package fragment

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/liteclient"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/ton"
	"github.com/xssnick/tonutils-go/ton/wallet"
)

// Fragment 官方收款钱包地址，请勿修改
const WalletAddress = "EQBAjaOyi2wGWlk-EDkSabqqnF-MrrwMadnwqrurKpkla9nE"

// ErrCookieExpired Fragment Cookie 失效（HTTP 401/403）。调用方需保留订单状态，等待人工更新 Cookie。
var ErrCookieExpired = errors.New("Fragment Cookie 已过期或无效")

// Client Fragment API 客户端
type Client struct {
	apiURL string
	cookie string
	client *http.Client
}

// RequestPayload Fragment API 请求参数
type RequestPayload struct {
	Query      string
	Months     int
	Recipient  string
	ID         string
	ShowSender int
	Method     string
}

// NewClient 创建 Fragment API 客户端
func NewClient(hash, cookie string) *Client {
	return &Client{
		apiURL: fmt.Sprintf("https://fragment.com/api/v1/%s", hash),
		cookie: cookie,
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

// SearchRecipient 查询接收者，返回 recipient ID
func (c *Client) SearchRecipient(username string) (string, error) {
	result, err := c.sendRequest(RequestPayload{
		Query:  username,
		Months: 3, // 随便填，不影响搜索
		Method: "searchPremiumGiftRecipient",
	})
	if err != nil {
		return "", fmt.Errorf("查询用户失败: %w", err)
	}
	recipient, ok := result["recipient"].(string)
	if !ok {
		return "", fmt.Errorf("未能获取 recipient")
	}
	return recipient, nil
}

// InitGiftRequest 初始化礼品请求，返回 reqId
func (c *Client) InitGiftRequest(recipient string, months int) (string, error) {
	result, err := c.sendRequest(RequestPayload{
		Recipient: recipient,
		Months:    months,
		Method:    "initGiftPremiumRequest",
	})
	if err != nil {
		return "", fmt.Errorf("初始化礼品请求失败: %w", err)
	}
	reqID, ok := result["req_id"].(string)
	if !ok {
		return "", fmt.Errorf("未能获取 req_id")
	}
	return reqID, nil
}

// ConfirmOrder 确认订单，返回过期时间
func (c *Client) ConfirmOrder(reqID string) (time.Time, error) {
	result, err := c.sendRequest(RequestPayload{
		ID:         reqID,
		ShowSender: 1,
		Method:     "getGiftPremiumLink",
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("确认订单失败: %w", err)
	}
	expireAfter, ok := result["expire_after"].(float64)
	if !ok {
		return time.Time{}, fmt.Errorf("未能获取 expire_after")
	}
	return time.Now().Add(time.Duration(expireAfter) * time.Second), nil
}

// GetPaymentInfo 获取支付信息（ref 和金额）
func (c *Client) GetPaymentInfo(reqID string) (ref string, amount string, err error) {
	ref, amount, err = c.getRawRequest(reqID)
	if err != nil {
		return "", "", fmt.Errorf("获取支付信息失败: %w", err)
	}
	return ref, amount, nil
}

// ExecutePayment 执行 TON 转账并返回交易 hash
func ExecutePayment(mnemonic string, duration string, amountTON string, ref string) (string, error) {
	return transferTon(mnemonic, duration, amountTON, ref)
}

// ====== 内部方法 ======

func (c *Client) sendRequest(payload RequestPayload) (map[string]interface{}, error) {
	data := url.Values{}
	if payload.Query != "" {
		data.Set("query", payload.Query)
	}
	if payload.Months != 0 {
		data.Set("months", strconv.Itoa(payload.Months))
	}
	if payload.Recipient != "" {
		data.Set("recipient", payload.Recipient)
	}
	if payload.ID != "" {
		data.Set("id", payload.ID)
	}
	if payload.ShowSender != 0 {
		data.Set("show_sender", strconv.Itoa(payload.ShowSender))
	}
	data.Set("method", payload.Method)

	req, err := http.NewRequest("POST", c.apiURL, bytes.NewBufferString(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", c.cookie)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("%w: HTTP %d: %s", ErrCookieExpired, resp.StatusCode, string(body))
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("接口返回异常状态码 %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("解析响应 JSON 失败: %w", err)
	}

	switch payload.Method {
	case "searchPremiumGiftRecipient":
		okVal, okBool := result["ok"].(bool)
		if !okBool || !okVal {
			return nil, fmt.Errorf("搜索用户失败，请检查用户名是否正确")
		}
		found, ok := result["found"].(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("接口返回数据异常: 缺少 'found' 字段")
		}
		recipient, ok := found["recipient"].(string)
		if !ok {
			return nil, fmt.Errorf("接口返回数据异常: 缺少 'recipient' 字段")
		}
		log.Printf("[Fragment] recipient: %s\n", recipient)
		return found, nil

	case "initGiftPremiumRequest":
		reqID, ok := result["req_id"].(string)
		if !ok {
			return nil, fmt.Errorf("接口返回数据异常: 缺少 'req_id' 字段")
		}
		log.Printf("[Fragment] req_id: %s\n", reqID)
		return result, nil

	case "getGiftPremiumLink":
		okVal, okBool := result["ok"].(bool)
		if !okBool || !okVal {
			return nil, fmt.Errorf("获取礼品链接失败")
		}
		if _, ok := result["expire_after"].(float64); !ok {
			return nil, fmt.Errorf("接口返回数据异常: 缺少 'expire_after' 字段")
		}
		return result, nil

	default:
		return nil, fmt.Errorf("未知的方法: %s", payload.Method)
	}
}

func (c *Client) getRawRequest(id string) (string, string, error) {
	apiURL := fmt.Sprintf("https://fragment.com/tonkeeper/rawRequest?id=%s", id)

	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", c.cookie)

	resp, err := c.client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		body, _ := io.ReadAll(resp.Body)
		return "", "", fmt.Errorf("%w: HTTP %d: %s", ErrCookieExpired, resp.StatusCode, string(body))
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", "", fmt.Errorf("接口返回异常状态码 %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", err
	}

	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", "", fmt.Errorf("解析响应 JSON 失败: %w", err)
	}

	bodyObj, ok := result["body"].(map[string]interface{})
	if !ok {
		return "", "", fmt.Errorf("缺少 'body' 字段")
	}

	params, ok := bodyObj["params"].(map[string]interface{})
	if !ok {
		return "", "", fmt.Errorf("缺少 'params' 字段")
	}

	messages, ok := params["messages"].([]interface{})
	if !ok || len(messages) == 0 {
		return "", "", fmt.Errorf("'messages' 为空或格式错误")
	}

	firstMessage, ok := messages[0].(map[string]interface{})
	if !ok {
		return "", "", fmt.Errorf("message 格式错误")
	}

	amount, ok := firstMessage["amount"].(float64)
	if !ok {
		return "", "", fmt.Errorf("缺少 'amount' 字段")
	}
	payAmount := fmt.Sprintf("%g", amount/1e9)

	rawPayload, ok := firstMessage["payload"].(string)
	if !ok {
		return "", "", fmt.Errorf("缺少 'payload' 字段")
	}

	log.Printf("[Fragment] 支付金额: %s TON\n", payAmount)

	// base64 解码 payload
	padding := len(rawPayload) % 4
	if padding > 0 {
		rawPayload += strings.Repeat("=", 4-padding)
	}
	decodedPayload, err := base64.StdEncoding.DecodeString(rawPayload)
	if err != nil {
		return "", "", fmt.Errorf("解码 payload 失败: %w", err)
	}

	ref := extractRef(string(decodedPayload))
	if len(ref) != 8 {
		return "", "", fmt.Errorf("未能提取有效 ref（需8位，实际: %q）", ref)
	}
	log.Printf("[Fragment] 提取 ref: %s\n", ref)

	return ref, payAmount, nil
}

func extractRef(payload string) string {
	i := strings.Index(payload, "#")
	if i == -1 {
		return ""
	}
	var b strings.Builder
	for i = i + 1; i < len(payload) && b.Len() < 8; i++ {
		ch := rune(payload[i])
		if unicode.IsLetter(ch) || unicode.IsNumber(ch) {
			b.WriteRune(ch)
		}
	}
	return b.String()
}

func transferTon(mnemonic string, duration string, amountTON string, ref string) (string, error) {
	client := liteclient.NewConnectionPool()

	err := client.AddConnectionsFromConfigUrl(context.Background(),
		"https://ton-blockchain.github.io/global.config.json")
	if err != nil {
		return "", fmt.Errorf("连接 TON 网络失败: %w", err)
	}

	api := ton.NewAPIClient(client)
	ctx := client.StickyContext(context.Background())

	// 初始化钱包
	words := strings.Split(mnemonic, " ")
	w, err := wallet.FromSeed(api, words, wallet.V4R2)
	if err != nil {
		return "", fmt.Errorf("钱包初始化失败: %w", err)
	}
	log.Printf("[TON] 钱包地址: %s\n", w.Address())

	block, err := api.CurrentMasterchainInfo(ctx)
	if err != nil {
		return "", fmt.Errorf("获取主链信息失败: %w", err)
	}

	balance, err := w.GetBalance(ctx, block)
	if err != nil {
		return "", fmt.Errorf("获取余额失败: %w", err)
	}
	log.Printf("[TON] 余额: %s TON\n", balance.TON())

	// 解析金额并校验余额
	amt, err := tlb.FromTON(amountTON)
	if err != nil {
		return "", fmt.Errorf("解析金额失败: %w", err)
	}

	reserveFee := tlb.MustFromTON("0.05")
	needed := new(big.Int).Add(amt.NanoTON(), reserveFee.NanoTON())

	if balance.NanoTON().Cmp(needed) < 0 {
		return "", fmt.Errorf("余额不足！需要 %s TON，当前 %s TON",
			tlb.FromNanoTON(needed).TON(), balance.TON())
	}

	// 构造备注
	comment, err := wallet.CreateCommentCell(
		fmt.Sprintf("Telegram Premium for %s months Ref#%s", duration, ref))
	if err != nil {
		return "", fmt.Errorf("创建备注失败: %w", err)
	}

	destAddr := address.MustParseAddr(WalletAddress)

	messages := []*wallet.Message{{
		Mode: 1,
		InternalMessage: &tlb.InternalMessage{
			Bounce:  false,
			DstAddr: destAddr,
			Amount:  amt,
			Body:    comment,
		},
	}}

	log.Printf("[TON] 付款 %s TON → %s\n", amountTON, destAddr)
	log.Println("[TON] 等待区块确认...")

	sendCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	tx, block, err := w.SendManyWaitTransaction(sendCtx, messages)
	if err != nil {
		return "", fmt.Errorf("转账失败: %w", err)
	}

	txHash := base64.StdEncoding.EncodeToString(tx.Hash)
	scanURL := fmt.Sprintf("https://tonscan.org/tx/%s", base64.URLEncoding.EncodeToString(tx.Hash))

	balance, _ = w.GetBalance(context.Background(), block)
	log.Printf("[TON] ✅ 交易成功! Hash: %s\n", txHash)
	log.Printf("[TON] 查看: %s\n", scanURL)
	log.Printf("[TON] 剩余余额: %s TON\n", balance.TON())

	return txHash, nil
}

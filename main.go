package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/joho/godotenv"
	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/liteclient"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/ton"
	"github.com/xssnick/tonutils-go/ton/wallet"
)

// Fragment 官方收款钱包地址，请勿修改
const FragmentWalletAddress = "EQBAjaOyi2wGWlk-EDkSabqqnF-MrrwMadnwqrurKpkla9nE"

type PaymentService struct {
	apiURL string
	cookie string
}

type RequestPayload struct {
	Query      string
	Months     int
	Recipient  string
	ID         string
	ShowSender int
	Method     string
}

// 程序入口
func main() {
	// 加载 .env 配置文件
	err := godotenv.Load()
	if err != nil {
		log.Fatal("配置文件加载失败，请检查 .env 文件是否存在！", err)
	}

	// ⚠️ 修复：env 变量必须在 godotenv.Load() 之后读取
	userName := os.Getenv("OpenUserName")
	durationStr := os.Getenv("OpenDuration")
	resHash := os.Getenv("ResHash")
	resCookie := os.Getenv("ResCookie")
	mnemonic := os.Getenv("WalletMnemonic")

	// 校验必填配置项
	if userName == "" || durationStr == "" || resHash == "" || resCookie == "" || mnemonic == "" {
		log.Fatal("配置缺失！请检查 .env 文件中 OpenUserName、OpenDuration、ResHash、ResCookie、WalletMnemonic 是否都已填写")
	}

	apiURL := fmt.Sprintf("https://fragment.com/api/v1/%s", resHash)

	duration, err := strconv.ParseInt(durationStr, 10, 64)
	if err != nil {
		log.Fatal("OpenDuration 格式错误，必须是数字:", err)
	}

	if duration != 3 && duration != 6 && duration != 12 {
		log.Fatal("OpenDuration 只支持 3、6、12 个月")
	}

	// 创建 PaymentService 实例
	ps := &PaymentService{
		apiURL: apiURL,
		cookie: resCookie,
	}

	// 1. 查询接收者信息
	payload1 := RequestPayload{
		Query:  userName,
		Months: int(duration),
		Method: "searchPremiumGiftRecipient",
	}
	result1, err := ps.SendRequest(payload1)
	if err != nil {
		log.Fatal("查询用户失败:", err)
	}
	recipient, ok := result1["recipient"].(string)
	if !ok {
		log.Fatal("查询用户失败: 未能获取 recipient")
	}
	log.Println("查询用户成功, recipient:", recipient)

	// 2. 初始化礼品请求，获取 reqId
	payload2 := RequestPayload{
		Recipient: recipient,
		Months:    int(duration),
		Method:    "initGiftPremiumRequest",
	}
	result2, err := ps.SendRequest(payload2)
	if err != nil {
		log.Fatal("初始化礼品请求失败:", err)
	}
	reqId, ok := result2["req_id"].(string)
	if !ok {
		log.Fatal("初始化礼品请求失败: 未能获取 req_id")
	}
	log.Println("获取 reqId 成功:", reqId)

	// 3. 确认订单，获取过期时间
	confirmOrder := RequestPayload{
		ID:         reqId,
		ShowSender: 1,
		Method:     "getGiftPremiumLink",
	}
	confirmResult, err := ps.SendRequest(confirmOrder)
	if err != nil {
		log.Fatal("确认订单失败:", err)
	}
	expireAfter, ok := confirmResult["expire_after"].(float64)
	if !ok {
		log.Fatal("确认订单失败: 未能获取 expire_after")
	}
	expireTime := time.Now().Add(time.Duration(expireAfter) * time.Second)
	log.Println("订单过期时间:", expireTime.Format("2006-01-02 15:04:05"))

	// 4. 获取支付信息（payload 和金额）
	payload, payAmount, err := ps.GetRawRequest(reqId)
	if err != nil {
		log.Fatal("获取支付信息失败:", err)
	}
	log.Printf("获取支付信息成功, ref: %s, 金额: %s TON\n", payload, payAmount)

	// 5. 执行 TON 转账
	transferTon(mnemonic, durationStr, payAmount, payload)
}

// SendRequest 发送请求到 Fragment API
func (ps *PaymentService) SendRequest(payload RequestPayload) (map[string]interface{}, error) {
	client := &http.Client{}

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

	req, err := http.NewRequest("POST", ps.apiURL, bytes.NewBufferString(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("创建请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", ps.cookie)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	// ⚠️ 修复：检查 HTTP 状态码
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("接口返回异常状态码 %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取响应失败: %w", err)
	}

	var result map[string]interface{}
	err = json.Unmarshal(body, &result)
	if err != nil {
		return nil, fmt.Errorf("解析响应 JSON 失败: %w", err)
	}

	method := payload.Method
	switch method {
	case "searchPremiumGiftRecipient":
		if ok, exists := result["ok"]; !exists || !ok.(bool) {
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
		log.Printf("recipient: %v\n", recipient)
		return found, nil

	case "initGiftPremiumRequest":
		reqID, ok := result["req_id"].(string)
		if !ok {
			return nil, fmt.Errorf("接口返回数据异常: 缺少 'req_id' 字段")
		}
		log.Printf("req_id: %v\n", reqID)
		return result, nil

	case "getGiftPremiumLink":
		if ok, exists := result["ok"]; !exists || !ok.(bool) {
			return nil, fmt.Errorf("获取礼品链接失败")
		}
		if _, ok := result["expire_after"].(float64); !ok {
			return nil, fmt.Errorf("接口返回数据异常: 缺少 'expire_after' 字段")
		}
		return result, nil

	default:
		return nil, fmt.Errorf("未知的方法: %s", method)
	}
}

// GetRawRequest 获取原始支付请求（金额和 payload）
func (ps *PaymentService) GetRawRequest(id string) (string, string, error) {
	apiURL := fmt.Sprintf("https://fragment.com/tonkeeper/rawRequest?id=%s", id)
	client := &http.Client{}

	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return "", "", fmt.Errorf("创建请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", ps.cookie)

	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	// ⚠️ 修复：检查 HTTP 状态码
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", "", fmt.Errorf("接口返回异常状态码 %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", fmt.Errorf("读取响应失败: %w", err)
	}

	var result map[string]interface{}
	// ⚠️ 修复：检查 JSON 解析错误
	if err := json.Unmarshal(body, &result); err != nil {
		return "", "", fmt.Errorf("解析响应 JSON 失败: %w", err)
	}

	bodyObj, ok := result["body"].(map[string]interface{})
	if !ok {
		return "", "", fmt.Errorf("接口返回数据异常: 缺少 'body' 字段")
	}

	params, ok := bodyObj["params"].(map[string]interface{})
	if !ok {
		return "", "", fmt.Errorf("接口返回数据异常: 缺少 'params' 字段")
	}

	messages, ok := params["messages"].([]interface{})
	if !ok || len(messages) == 0 {
		return "", "", fmt.Errorf("接口返回数据异常: 'messages' 字段为空或格式错误")
	}

	firstMessage, ok := messages[0].(map[string]interface{})
	if !ok {
		return "", "", fmt.Errorf("接口返回数据异常: message 格式错误")
	}

	amount, ok := firstMessage["amount"].(float64)
	if !ok {
		return "", "", fmt.Errorf("接口返回数据异常: 缺少 'amount' 字段")
	}
	payAmount := fmt.Sprintf("%g", amount/1e9)

	rawPayload, ok := firstMessage["payload"].(string)
	if !ok {
		return "", "", fmt.Errorf("接口返回数据异常: 缺少 'payload' 字段")
	}

	log.Printf("支付金额: %s TON\n", payAmount)

	// base64 解码 payload
	padding := len(rawPayload) % 4
	if padding > 0 {
		rawPayload += strings.Repeat("=", 4-padding)
	}
	decodedPayload, err := base64.StdEncoding.DecodeString(rawPayload)
	if err != nil {
		return "", "", fmt.Errorf("解码 payload 失败: %w", err)
	}

	// 从解码后的 payload 中提取 ref 引用号
	ref := extractRefFromPayload(string(decodedPayload))
	if len(ref) != 8 {
		return "", "", fmt.Errorf("未能从 payload 中提取到有效的 ref（需要8位字符，实际提取到: %q）", ref)
	}
	log.Println("提取到的 ref:", ref)

	return ref, payAmount, nil
}

// extractRefFromPayload 从解码后的 payload 中提取 Ref# 后面的引用号
func extractRefFromPayload(payload string) string {
	i := strings.Index(payload, "#")
	if i == -1 {
		return ""
	}

	var refStr strings.Builder
	for i = i + 1; i < len(payload) && refStr.Len() < 8; i++ {
		ch := rune(payload[i])
		if unicode.IsLetter(ch) || unicode.IsNumber(ch) {
			refStr.WriteRune(ch)
		}
	}
	return refStr.String()
}

// transferTon 执行 TON 转账
func transferTon(mnemonic string, duration string, payAmount string, payload string) {
	client := liteclient.NewConnectionPool()

	configUrl := "https://ton-blockchain.github.io/global.config.json"
	err := client.AddConnectionsFromConfigUrl(context.Background(), configUrl)
	if err != nil {
		log.Fatal("连接 TON 网络失败:", err)
	}

	api := ton.NewAPIClient(client)
	ctx := client.StickyContext(context.Background())

	// 获取最新区块信息
	b, err := api.CurrentMasterchainInfo(ctx)
	if err != nil {
		log.Fatal("获取主链信息失败:", err)
	}

	// 检查 Fragment 官方钱包状态
	addr := address.MustParseAddr(FragmentWalletAddress)
	res, err := api.WaitForBlock(b.SeqNo).GetAccount(ctx, b, addr)
	if err != nil {
		log.Fatal("获取 Fragment 钱包账户失败:", err)
	}

	log.Printf("Fragment 钱包活跃状态: %v\n", res.IsActive)
	if res.IsActive {
		log.Printf("Fragment 钱包余额: %s TON\n", res.State.Balance.TON())
	}

	// 初始化用户钱包
	words := strings.Split(mnemonic, " ")
	w, err := wallet.FromSeed(api, words, wallet.V4R2)
	if err != nil {
		log.Fatal("钱包初始化失败，请检查助记词:", err)
	}
	log.Println("你的钱包地址:", w.Address())

	block, err := api.CurrentMasterchainInfo(ctx)
	if err != nil {
		log.Fatal("获取主链信息失败:", err)
	}

	balance, err := w.GetBalance(ctx, block)
	if err != nil {
		log.Fatal("获取钱包余额失败:", err)
	}
	log.Printf("你的钱包余额: %s TON\n", balance.TON())

	// ⚠️ 修复：解析支付的 TON 金额，校验余额是否足够
	amountTON, err := tlb.FromTON(payAmount)
	if err != nil {
		log.Fatal("解析支付金额失败:", err)
	}

	// 预留 0.05 TON 作为手续费
	reserveFee := tlb.MustFromTON("0.05")
	neededBalance := new(big.Int).Add(amountTON.NanoTON(), reserveFee.NanoTON())

	if balance.NanoTON().Cmp(neededBalance) < 0 {
		log.Fatalf("余额不足！需要 %s TON（含手续费 0.05 TON），当前余额 %s TON",
			tlb.FromNanoTON(neededBalance).TON(), balance.TON())
	}

	// 构造转账消息
	comment, err := wallet.CreateCommentCell(
		fmt.Sprintf("Telegram Premium for %s months Ref#%s", duration, payload))
	if err != nil {
		log.Fatal("创建交易备注失败:", err)
	}

	destAddr := address.MustParseAddr(FragmentWalletAddress)

	messages := []*wallet.Message{
		{
			Mode: 1,
			InternalMessage: &tlb.InternalMessage{
				Bounce:  false,
				DstAddr: destAddr,
				Amount:  amountTON,
				Body:    comment,
			},
		},
	}

	log.Printf("付款地址: %s, 金额: %s TON\n", destAddr, payAmount)
	log.Println("发送付款请求并等待区块确认中...")

	tx, block, err := w.SendManyWaitTransaction(context.Background(), messages)
	if err != nil {
		log.Fatal("转账失败:", err)
	}

	balance, err = w.GetBalance(context.Background(), block)
	if err != nil {
		log.Fatal("获取转账后余额失败:", err)
	}

	log.Println("✅ 区块已确认，交易成功!")
	log.Printf("交易 Hash: %s\n", base64.StdEncoding.EncodeToString(tx.Hash))
	log.Printf("查看交易: https://tonscan.org/tx/%s\n", base64.URLEncoding.EncodeToString(tx.Hash))
	log.Printf("钱包剩余余额: %s TON\n", balance.TON())
}

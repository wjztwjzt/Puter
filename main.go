package main

import (
	"log"
	"os"
	"strconv"

	"github.com/joho/godotenv"
	"AutoOpenTelegramPremium/internal/fragment"
)

func main() {
	err := godotenv.Load()
	if err != nil {
		log.Fatal("配置文件加载失败，请检查 .env 文件是否存在！", err)
	}

	userName := os.Getenv("OpenUserName")
	durationStr := os.Getenv("OpenDuration")
	resHash := os.Getenv("ResHash")
	resCookie := os.Getenv("ResCookie")
	mnemonic := os.Getenv("WalletMnemonic")

	if userName == "" || durationStr == "" || resHash == "" || resCookie == "" || mnemonic == "" {
		log.Fatal("配置缺失！请检查 OpenUserName、OpenDuration、ResHash、ResCookie、WalletMnemonic")
	}

	duration, err := strconv.ParseInt(durationStr, 10, 64)
	if err != nil || (duration != 3 && duration != 6 && duration != 12) {
		log.Fatal("OpenDuration 只支持 3、6、12")
	}

	client := fragment.NewClient(resHash, resCookie)

	// 1. 搜索用户
	recipient, err := client.SearchRecipient(userName)
	if err != nil {
		log.Fatal("查询用户失败:", err)
	}
	log.Println("recipient:", recipient)

	// 2. 初始化礼品请求
	reqID, err := client.InitGiftRequest(recipient, int(duration))
	if err != nil {
		log.Fatal("初始化请求失败:", err)
	}
	log.Println("reqId:", reqID)

	// 3. 确认订单
	expireTime, err := client.ConfirmOrder(reqID)
	if err != nil {
		log.Fatal("确认订单失败:", err)
	}
	log.Println("订单过期时间:", expireTime.Format("2006-01-02 15:04:05"))

	// 4. 获取支付信息
	ref, amount, err := client.GetPaymentInfo(reqID)
	if err != nil {
		log.Fatal("获取支付信息失败:", err)
	}
	log.Printf("ref: %s, 金额: %s TON\n", ref, amount)

	// 5. 转账
	txHash, err := fragment.ExecutePayment(mnemonic, durationStr, amount, ref)
	if err != nil {
		log.Fatal("支付失败:", err)
	}
	log.Println("交易 Hash:", txHash)
	log.Println("✅ 开通完成!")
}

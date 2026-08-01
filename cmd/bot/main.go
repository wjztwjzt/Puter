package main

import (
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/joho/godotenv"

	"AutoOpenTelegramPremium/internal/bot"
	"AutoOpenTelegramPremium/internal/database"
)

func main() {
	// 加载配置
	if err := godotenv.Load(); err != nil {
		log.Println("⚠️ .env 文件未找到，使用系统环境变量")
	}

	// 数据库配置
	mysqlDSN := os.Getenv("MYSQL_DSN")
	if mysqlDSN == "" {
		log.Fatal("❌ 未配置 MYSQL_DSN，请设置数据库连接串")
	}

	// 连接数据库
	db, err := database.New(mysqlDSN)
	if err != nil {
		log.Fatal("数据库连接失败:", err)
	}
	defer db.Close()

	// 价格配置
	price3M := parsePrice(os.Getenv("PRICE_3M"), 15)
	price6M := parsePrice(os.Getenv("PRICE_6M"), 28)
	price12M := parsePrice(os.Getenv("PRICE_12M"), 50)

	// 库存配置
	stock3M := parseInt(os.Getenv("STOCK_3M"), 0)
	stock6M := parseInt(os.Getenv("STOCK_6M"), 0)
	stock12M := parseInt(os.Getenv("STOCK_12M"), 0)

	// 机器人配置
	config := bot.Config{
		Token:               os.Getenv("BOT_TOKEN"),
		USDTAddress:         os.Getenv("USDT_ADDRESS"),
		FragmentHash:        os.Getenv("ResHash"),
		FragmentCookie:      os.Getenv("ResCookie"),
		Mnemonic:            os.Getenv("WalletMnemonic"),
		SupportURL:          os.Getenv("SUPPORT_URL"),
		AdminID:             parseInt64(os.Getenv("ADMIN_ID"), 0),
		AdminNotifyBotToken: os.Getenv("ADMIN_NOTIFY_BOT_TOKEN"),
		AdminNotifyChatID:   parseInt64(os.Getenv("ADMIN_NOTIFY_CHAT_ID"), 0),
		Price3M:             price3M,
		Price6M:             price6M,
		Price12M:            price12M,
		Stock3M:             stock3M,
		Stock6M:             stock6M,
		Stock12M:            stock12M,
	}

	// 校验
	if config.Token == "" || config.USDTAddress == "" ||
		config.FragmentHash == "" || config.FragmentCookie == "" ||
		config.Mnemonic == "" {
		log.Fatal("❌ 配置缺失！请检查 BOT_TOKEN/USDT_ADDRESS/ResHash/ResCookie/WalletMnemonic")
	}

	// 启动机器人
	handler, err := bot.NewHandler(db, config)
	if err != nil {
		log.Fatal("启动机器人失败:", err)
	}

	log.Println("🚀 Telegram Premium 代开机器人启动成功!")
	log.Printf("   USDT 收款地址: %s", config.USDTAddress)
	log.Printf("   价格: 3月=%.0fU | 6月=%.0fU | 12月=%.0fU",
		config.Price3M, config.Price6M, config.Price12M)
	log.Printf("   库存: 3月=%d | 6月=%d | 12月=%d",
		config.Stock3M, config.Stock6M, config.Stock12M)

	// 优雅关闭
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		log.Println("\n🛑 收到停止信号，正在关闭...")
		handler.Stop()
		return
	}()

	handler.Start()
}

func parsePrice(s string, defaultVal float64) float64 {
	if s == "" {
		return defaultVal
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return defaultVal
	}
	return v
}

func parseInt(s string, defaultVal int) int {
	if s == "" {
		return defaultVal
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return defaultVal
	}
	return v
}

func parseInt64(s string, defaultVal int64) int64 {
	if s == "" {
		return defaultVal
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return defaultVal
	}
	return v
}

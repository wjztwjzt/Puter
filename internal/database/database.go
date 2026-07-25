package database

import (
	"database/sql"
	"fmt"
	"log"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// Order 订单
type Order struct {
	ID               int64
	OrderNo          string  // 订单号（001-999）
	TelegramUserID   int64
	TelegramUsername string
	TargetUsername   string  // 接收 Premium 的 TG 用户名
	Duration         int     // 3/6/12 月
	AmountUSDT       float64 // USDT 金额（如 15.0）
	PayAmount        float64 // 实际支付金额（如 15.0xx）
	Status           string  // pending/paid/processing/completed/failed
	TxHash           string
	FragmentReqID    string
	FragmentRef      string
	CreatedAt        time.Time
	PaidAt           sql.NullTime
	CompletedAt      sql.NullTime
}

// Payment USDT 支付记录
type Payment struct {
	ID             int64
	OrderNo        string
	TxHash         string
	FromAddress    string
	Amount         float64
	BlockTimestamp int64
	CreatedAt      time.Time
}

// DB 数据库操作
type DB struct {
	conn *sql.DB
}

// New 创建数据库连接并执行迁移
func New(dsn string) (*DB, error) {
	conn, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("连接数据库失败: %w", err)
	}
	conn.SetMaxOpenConns(10)
	conn.SetMaxIdleConns(5)
	conn.SetConnMaxLifetime(5 * time.Minute)

	if err := conn.Ping(); err != nil {
		return nil, fmt.Errorf("数据库 Ping 失败: %w", err)
	}

	db := &DB{conn: conn}
	if err := db.migrate(); err != nil {
		return nil, fmt.Errorf("数据库迁移失败: %w", err)
	}

	log.Println("[DB] 数据库连接成功")
	return db, nil
}

func (d *DB) migrate() error {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS orders (
			id BIGINT AUTO_INCREMENT PRIMARY KEY,
			order_no VARCHAR(3) NOT NULL,
			telegram_user_id BIGINT NOT NULL,
			telegram_username VARCHAR(64) NOT NULL DEFAULT '',
			target_username VARCHAR(64) NOT NULL,
			duration INT NOT NULL,
			amount_usdt DECIMAL(10,2) NOT NULL,
			pay_amount DECIMAL(10,3) NOT NULL,
			status ENUM('pending','paid','processing','completed','failed') NOT NULL DEFAULT 'pending',
			tx_hash VARCHAR(128) DEFAULT '',
			fragment_req_id VARCHAR(64) DEFAULT '',
			fragment_ref VARCHAR(16) DEFAULT '',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			paid_at TIMESTAMP NULL,
			completed_at TIMESTAMP NULL,
			INDEX idx_order_no (order_no),
			INDEX idx_pay_amount (pay_amount),
			INDEX idx_status (status),
			INDEX idx_tg_user (telegram_user_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

		`CREATE TABLE IF NOT EXISTS payments (
			id BIGINT AUTO_INCREMENT PRIMARY KEY,
			order_no VARCHAR(3) NOT NULL,
			tx_hash VARCHAR(128) NOT NULL,
			from_address VARCHAR(64) NOT NULL DEFAULT '',
			amount DECIMAL(10,3) NOT NULL,
			block_timestamp BIGINT NOT NULL DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE KEY uk_tx_hash (tx_hash),
			INDEX idx_order_no (order_no)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}

	for _, t := range tables {
		if _, err := d.conn.Exec(t); err != nil {
			return fmt.Errorf("数据库迁移失败: %w", err)
		}
	}

	// 兼容旧库：把 order_no 的 UNIQUE KEY 改为普通 INDEX，避免历史订单占用编号
	if _, err := d.conn.Exec(`ALTER TABLE orders DROP INDEX uk_order_no`); err != nil {
		log.Printf("[DB] 迁移: DROP INDEX uk_order_no 跳过 (%v)\n", err)
	} else {
		log.Println("[DB] 迁移: 已删除 orders.uk_order_no UNIQUE 约束")
		if _, err := d.conn.Exec(`ALTER TABLE orders ADD INDEX idx_order_no (order_no)`); err != nil {
			log.Printf("[DB] 迁移: 补建 idx_order_no 失败 (%v)\n", err)
		}
	}

	return nil
}

// ====== Order CRUD ======

// CreateOrder 创建新订单，自动分配 order_no（最后三位）
func (d *DB) CreateOrder(telegramUserID int64, telegramUsername, targetUsername string, duration int, amountUSDT float64) (*Order, error) {
	// 生成唯一订单号：找到最小未使用的 000-999
	orderNo, err := d.allocateOrderNo()
	if err != nil {
		return nil, err
	}

	payAmount := amountUSDT + float64(orderNoInt(orderNo))/1000.0

	order := &Order{
		OrderNo:          orderNo,
		TelegramUserID:   telegramUserID,
		TelegramUsername: telegramUsername,
		TargetUsername:   targetUsername,
		Duration:         duration,
		AmountUSDT:       amountUSDT,
		PayAmount:        payAmount,
		Status:           "pending",
	}

	_, err = d.conn.Exec(
		`INSERT INTO orders (order_no, telegram_user_id, telegram_username, target_username, duration, amount_usdt, pay_amount, status)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		order.OrderNo, order.TelegramUserID, order.TelegramUsername,
		order.TargetUsername, order.Duration, order.AmountUSDT, order.PayAmount, order.Status,
	)
	if err != nil {
		return nil, fmt.Errorf("创建订单失败: %w", err)
	}

	log.Printf("[DB] 新订单: #%s %s → @%s %d月 %.3f USDT\n",
		order.OrderNo, telegramUsername, targetUsername, duration, payAmount)
	return order, nil
}

// MarkPaid 标记订单已付款（仅当前状态为 pending 时生效）
func (d *DB) MarkPaid(orderNo string, txHash string) error {
	_, err := d.conn.Exec(
		`UPDATE orders SET status='paid', tx_hash=?, paid_at=NOW()
		 WHERE order_no=? AND status='pending'`,
		txHash, orderNo,
	)
	return err
}

// MarkProcessing 标记订单处理中（仅当前状态为 paid 时生效）
func (d *DB) MarkProcessing(orderNo string, reqID string) error {
	_, err := d.conn.Exec(
		`UPDATE orders SET status='processing', fragment_req_id=?
		 WHERE order_no=? AND status='paid'`,
		reqID, orderNo,
	)
	return err
}

// MarkCompleted 标记订单已完成（仅 paid/processing 状态下生效）
func (d *DB) MarkCompleted(orderNo string, ref string) error {
	_, err := d.conn.Exec(
		`UPDATE orders SET status='completed', fragment_ref=?, completed_at=NOW()
		 WHERE order_no=? AND status IN ('paid','processing')`,
		ref, orderNo,
	)
	return err
}

// MarkFailed 标记订单失败（终态订单不再变更）
func (d *DB) MarkFailed(orderNo string) error {
	_, err := d.conn.Exec(
		`UPDATE orders SET status='failed'
		 WHERE order_no=? AND status NOT IN ('completed','failed')`,
		orderNo,
	)
	return err
}

// GetPendingOrders 获取所有待付款订单
func (d *DB) GetPendingOrders() ([]*Order, error) {
	rows, err := d.conn.Query(
		`SELECT id, order_no, telegram_user_id, telegram_username, target_username,
		        duration, amount_usdt, pay_amount, status, tx_hash,
		        fragment_req_id, fragment_ref, created_at, paid_at, completed_at
		 FROM orders WHERE status='pending'
		   AND created_at > NOW() - INTERVAL 10 MINUTE
		 ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var orders []*Order
	for rows.Next() {
		o := &Order{}
		var paidAt, completedAt sql.NullTime
		if err := rows.Scan(&o.ID, &o.OrderNo, &o.TelegramUserID, &o.TelegramUsername,
			&o.TargetUsername, &o.Duration, &o.AmountUSDT, &o.PayAmount,
			&o.Status, &o.TxHash, &o.FragmentReqID, &o.FragmentRef,
			&o.CreatedAt, &paidAt, &completedAt); err != nil {
			return nil, err
		}
		o.PaidAt = paidAt
		o.CompletedAt = completedAt
		orders = append(orders, o)
	}
	return orders, nil
}

// GetOrderByNo 根据订单号获取最近一条活跃订单
// order_no 允许历史复用，需通过 status + 最新 id 唯一定位
func (d *DB) GetOrderByNo(orderNo string) (*Order, error) {
	order := &Order{}
	var paidAt, completedAt sql.NullTime
	err := d.conn.QueryRow(
		`SELECT id, order_no, telegram_user_id, telegram_username, target_username,
		        duration, amount_usdt, pay_amount, status, tx_hash,
		        fragment_req_id, fragment_ref, created_at, paid_at, completed_at
		 FROM orders
		 WHERE order_no = ?
		   AND status IN ('pending','paid','processing')
		 ORDER BY id DESC LIMIT 1`,
		orderNo,
	).Scan(&order.ID, &order.OrderNo, &order.TelegramUserID, &order.TelegramUsername,
		&order.TargetUsername, &order.Duration, &order.AmountUSDT, &order.PayAmount,
		&order.Status, &order.TxHash, &order.FragmentReqID, &order.FragmentRef,
		&order.CreatedAt, &paidAt, &completedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	order.PaidAt = paidAt
	order.CompletedAt = completedAt
	return order, nil
}

// GetOrdersInFulfillment 获取需要恢复履约的订单（重启时用）
// paid: 已收款但未开始 Fragment 调用，可自动重跑
// processing: 已进入 Fragment 流程，仅告警管理员人工核查
func (d *DB) GetOrdersInFulfillment() ([]*Order, error) {
	rows, err := d.conn.Query(
		`SELECT id, order_no, telegram_user_id, telegram_username, target_username,
		        duration, amount_usdt, pay_amount, status, tx_hash,
		        fragment_req_id, fragment_ref, created_at, paid_at, completed_at
		 FROM orders WHERE status IN ('paid','processing')
		 ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var orders []*Order
	for rows.Next() {
		o := &Order{}
		var paidAt, completedAt sql.NullTime
		if err := rows.Scan(&o.ID, &o.OrderNo, &o.TelegramUserID, &o.TelegramUsername,
			&o.TargetUsername, &o.Duration, &o.AmountUSDT, &o.PayAmount,
			&o.Status, &o.TxHash, &o.FragmentReqID, &o.FragmentRef,
			&o.CreatedAt, &paidAt, &completedAt); err != nil {
			return nil, err
		}
		o.PaidAt = paidAt
		o.CompletedAt = completedAt
		orders = append(orders, o)
	}
	return orders, nil
}

// GetUserRecentOrder 获取用户最近订单（防重复下单）
func (d *DB) GetUserRecentOrder(telegramUserID int64, minutes int) (*Order, error) {
	order := &Order{}
	var paidAt, completedAt sql.NullTime
	err := d.conn.QueryRow(
		`SELECT id, order_no, telegram_user_id, telegram_username, target_username,
		        duration, amount_usdt, pay_amount, status, tx_hash,
		        fragment_req_id, fragment_ref, created_at, paid_at, completed_at
		 FROM orders
		 WHERE telegram_user_id = ?
		   AND status IN ('pending','paid','processing')
		   AND created_at > DATE_SUB(NOW(), INTERVAL ? MINUTE)
		 ORDER BY created_at DESC LIMIT 1`,
		telegramUserID, minutes,
	).Scan(&order.ID, &order.OrderNo, &order.TelegramUserID, &order.TelegramUsername,
		&order.TargetUsername, &order.Duration, &order.AmountUSDT, &order.PayAmount,
		&order.Status, &order.TxHash, &order.FragmentReqID, &order.FragmentRef,
		&order.CreatedAt, &paidAt, &completedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	order.PaidAt = paidAt
	order.CompletedAt = completedAt
	return order, nil
}

// ====== Payment CRUD ======

// RecordPayment 记录支付
func (d *DB) RecordPayment(orderNo string, txHash string, fromAddress string, amount float64, blockTimestamp int64) error {
	_, err := d.conn.Exec(
		`INSERT INTO payments (order_no, tx_hash, from_address, amount, block_timestamp)
		 VALUES (?, ?, ?, ?, ?)`,
		orderNo, txHash, fromAddress, amount, blockTimestamp,
	)
	return err
}

// IsTxHashProcessed 检查交易是否已处理
func (d *DB) IsTxHashProcessed(txHash string) (bool, error) {
	var count int
	err := d.conn.QueryRow(`SELECT COUNT(*) FROM payments WHERE tx_hash = ?`, txHash).Scan(&count)
	return count > 0, err
}

// Close 关闭连接
func (d *DB) Close() error {
	return d.conn.Close()
}

// ====== 内部方法 ======

func (d *DB) allocateOrderNo() (string, error) {
	// 只要没有活跃订单（pending/paid/processing）占用该编号即可复用
	// 保留历史 completed/failed 记录，避免删数据；靠 idx_order_no 快速查询
	for i := 1; i < 1000; i++ {
		no := fmt.Sprintf("%03d", i)
		var activeCount int
		err := d.conn.QueryRow(
			`SELECT COUNT(*) FROM orders WHERE order_no = ? AND status IN ('pending','paid','processing')`,
			no,
		).Scan(&activeCount)
		if err != nil {
			return "", err
		}
		if activeCount == 0 {
			return no, nil
		}
	}
	return "", fmt.Errorf("无可用订单号（999个全部占用）")
}

func orderNoInt(s string) int {
	var n int
	fmt.Sscanf(s, "%d", &n)
	return n
}

package database

import (
	"database/sql"
	"fmt"
	"log"
	"math/rand"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// PremiumOrder 代充订单（ad_killer.premium_orders）
type PremiumOrder struct {
	ID               int64
	OrderNo          string
	TelegramUserID   int64
	TelegramUsername string
	TargetUsername   string
	Duration         int
	AmountUSDT       float64
	Status           string
	FragmentReqID    string
	FragmentRef      string
	CreatedAt        time.Time
	CompletedAt      sql.NullTime
}

// DepositOrder 充值订单（ad_killer.deposit_orders，与 Python bot 共享）
type DepositOrder struct {
	ID        int64
	UserID    int64
	Amount    float64
	OrderNo   string
	PayAmount float64
	TxHash    string
	Status    string
	CreatedAt time.Time
}

// DB 数据库操作（连接 ad_killer 共享库）
type DB struct {
	conn *sql.DB
}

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

	log.Println("[DB] 数据库连接成功 (ad_killer 共享库)")
	return db, nil
}

func (d *DB) migrate() error {
	tables := []string{
		`CREATE TABLE IF NOT EXISTS premium_orders (
			id BIGINT AUTO_INCREMENT PRIMARY KEY,
			order_no VARCHAR(3) NOT NULL,
			telegram_user_id BIGINT NOT NULL,
			telegram_username VARCHAR(64) NOT NULL DEFAULT '',
			target_username VARCHAR(64) NOT NULL,
			duration INT NOT NULL,
			amount_usdt DECIMAL(10,2) NOT NULL,
			status ENUM('pending','paid','processing','completed','failed') NOT NULL DEFAULT 'pending',
			fragment_req_id VARCHAR(64) DEFAULT '',
			fragment_ref VARCHAR(16) DEFAULT '',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			completed_at TIMESTAMP NULL,
			INDEX idx_po_no (order_no),
			INDEX idx_po_status (status),
			INDEX idx_po_tg_user (telegram_user_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	}

	for _, t := range tables {
		if _, err := d.conn.Exec(t); err != nil {
			return fmt.Errorf("创建 premium_orders 表失败: %w", err)
		}
	}
	return nil
}

func (d *DB) Close() error {
	return d.conn.Close()
}

// ==================== 钱包操作（共享 users / wallet_transactions） ====================

func (d *DB) GetWalletBalance(userID int64) (float64, error) {
	var balance sql.NullFloat64
	err := d.conn.QueryRow(
		"SELECT wallet_balance FROM users WHERE user_id = ?", userID,
	).Scan(&balance)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("查询余额失败: %w", err)
	}
	if !balance.Valid {
		return 0, nil
	}
	return balance.Float64, nil
}

// AddWalletBalance 入账（充值匹配成功后调用）
// 使用原子 SQL 累加，避免与 Python bot 的原子加/减语句并发时读改写丢钱
func (d *DB) AddWalletBalance(userID int64, amount float64, txHash string) (float64, error) {
	tx, err := d.conn.Begin()
	if err != nil {
		return 0, fmt.Errorf("开启事务失败: %w", err)
	}
	defer tx.Rollback()

	newBalance, err := AddWalletBalanceTx(tx, userID, amount, txHash)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交事务失败: %w", err)
	}
	return newBalance, nil
}

// AddWalletBalanceTx 在给定事务内执行入账，用于与其他 DB 操作合并事务
func AddWalletBalanceTx(tx *sql.Tx, userID int64, amount float64, txHash string) (float64, error) {
	// 原子累加：单条 SQL 完成 upsert + 加款，MySQL 会串行化同行更新
	// 与 Python 侧的 wallet_balance=wallet_balance+VALUES(...) 语义一致，杜绝跨进程读改写竞争
	_, err := tx.Exec(
		`INSERT INTO users (user_id, wallet_balance) VALUES (?, ?)
		 ON DUPLICATE KEY UPDATE wallet_balance=wallet_balance+VALUES(wallet_balance)`,
		userID, amount,
	)
	if err != nil {
		return 0, fmt.Errorf("累加余额失败: %w", err)
	}

	var newBalance float64
	if err := tx.QueryRow(
		"SELECT wallet_balance FROM users WHERE user_id = ?", userID,
	).Scan(&newBalance); err != nil {
		return 0, fmt.Errorf("查询新余额失败: %w", err)
	}

	if _, err := tx.Exec(
		`INSERT INTO wallet_transactions (user_id, type, amount, balance_after, tx_hash, remark)
		 VALUES (?, 'deposit', ?, ?, ?, 'TRC20 充值')`,
		userID, amount, newBalance, txHash,
	); err != nil {
		return 0, fmt.Errorf("写流水失败: %w", err)
	}
	return newBalance, nil
}

// DeductWalletBalance 扣款（购买 Premium 时调用）
// 使用条件 UPDATE (WHERE wallet_balance>=amount) 原子扣款，跨进程并发也不会扣穿到负数
func (d *DB) DeductWalletBalance(userID int64, amount float64, orderNo string) error {
	tx, err := d.conn.Begin()
	if err != nil {
		return fmt.Errorf("开启事务失败: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.Exec(
		`UPDATE users SET wallet_balance=wallet_balance-?
		 WHERE user_id=? AND wallet_balance>=?`,
		amount, userID, amount,
	)
	if err != nil {
		return fmt.Errorf("扣款失败: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		// 用户不存在或余额不足
		var balance sql.NullFloat64
		_ = tx.QueryRow(
			"SELECT wallet_balance FROM users WHERE user_id=?", userID,
		).Scan(&balance)
		if !balance.Valid {
			return fmt.Errorf("用户不存在，请先充值")
		}
		return fmt.Errorf("余额不足: 需要 %.2f USDT，当前 %.2f USDT", amount, balance.Float64)
	}

	var newBalance float64
	if err := tx.QueryRow(
		"SELECT wallet_balance FROM users WHERE user_id=?", userID,
	).Scan(&newBalance); err != nil {
		return fmt.Errorf("查询新余额失败: %w", err)
	}

	if _, err := tx.Exec(
		`INSERT INTO wallet_transactions (user_id, type, amount, balance_after, remark)
		 VALUES (?, 'premium_purchase', ?, ?, ?)`,
		userID, amount, newBalance,
		fmt.Sprintf("购买 Premium 订单 #%s", orderNo),
	); err != nil {
		return fmt.Errorf("写流水失败: %w", err)
	}

	return tx.Commit()
}

// RefundWalletBalance 退款（Fragment 开通失败时调用）
// 原子累加，与 AddWalletBalance 一致，避免跨进程读改写丢款
func (d *DB) RefundWalletBalance(userID int64, amount float64) error {
	tx, err := d.conn.Begin()
	if err != nil {
		return fmt.Errorf("开启事务失败: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`INSERT INTO users (user_id, wallet_balance) VALUES (?, ?)
		 ON DUPLICATE KEY UPDATE wallet_balance=wallet_balance+VALUES(wallet_balance)`,
		userID, amount,
	); err != nil {
		return fmt.Errorf("退款累加失败: %w", err)
	}

	var newBalance float64
	if err := tx.QueryRow(
		"SELECT wallet_balance FROM users WHERE user_id = ?", userID,
	).Scan(&newBalance); err != nil {
		return fmt.Errorf("查询新余额失败: %w", err)
	}

	if _, err := tx.Exec(
		`INSERT INTO wallet_transactions (user_id, type, amount, balance_after, remark)
		 VALUES (?, 'refund', ?, ?, 'Premium 开通失败退款')`,
		userID, amount, newBalance,
	); err != nil {
		return fmt.Errorf("写退款流水失败: %w", err)
	}

	return tx.Commit()
}

// ==================== premium_orders ====================

func (d *DB) CreatePremiumOrder(telegramUserID int64, telegramUsername, targetUsername string,
	duration int, amountUSDT float64) (*PremiumOrder, error) {

	orderNo, err := d.allocatePremiumOrderNo()
	if err != nil {
		return nil, err
	}

	order := &PremiumOrder{
		OrderNo:          orderNo,
		TelegramUserID:   telegramUserID,
		TelegramUsername: telegramUsername,
		TargetUsername:   targetUsername,
		Duration:         duration,
		AmountUSDT:       amountUSDT,
		Status:           "pending",
	}

	// INSERT ... WHERE NOT EXISTS 原子分配，消除 TOCTOU 撞号窗口
	result, err := d.conn.Exec(
		`INSERT INTO premium_orders (order_no, telegram_user_id, telegram_username,
		 target_username, duration, amount_usdt, status)
		 SELECT ?, ?, ?, ?, ?, ?, 'pending'
		 WHERE NOT EXISTS (
		     SELECT 1 FROM premium_orders WHERE order_no=? AND status IN ('pending','paid','processing')
		 )`,
		order.OrderNo, order.TelegramUserID, order.TelegramUsername,
		order.TargetUsername, order.Duration, order.AmountUSDT,
		order.OrderNo,
	)
	if err != nil {
		return nil, fmt.Errorf("创建订单失败: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return nil, fmt.Errorf("订单号冲突，请重试")
	}
	order.ID, _ = result.LastInsertId()

	log.Printf("[DB] 新 Premium 订单: #%s @%s %d月 %.2f USDT\n",
		order.OrderNo, targetUsername, duration, amountUSDT)
	return order, nil
}

func (d *DB) MarkPremiumPaid(orderNo string) error {
	_, err := d.conn.Exec(
		`UPDATE premium_orders SET status='paid'
		 WHERE order_no=? AND status='pending'`, orderNo,
	)
	return err
}

func (d *DB) MarkPremiumProcessing(orderNo, reqID string) error {
	_, err := d.conn.Exec(
		`UPDATE premium_orders SET status='processing', fragment_req_id=?
		 WHERE order_no=? AND status='paid'`, reqID, orderNo,
	)
	return err
}

func (d *DB) MarkPremiumCompleted(orderNo, ref string) error {
	_, err := d.conn.Exec(
		`UPDATE premium_orders SET status='completed', fragment_ref=?, completed_at=NOW()
		 WHERE order_no=? AND status IN ('paid','processing')`, ref, orderNo,
	)
	return err
}

func (d *DB) MarkPremiumFailed(orderNo string) error {
	_, err := d.conn.Exec(
		`UPDATE premium_orders SET status='failed'
		 WHERE order_no=? AND status NOT IN ('completed','failed')`, orderNo,
	)
	return err
}

func (d *DB) GetPremiumOrderByNo(orderNo string) (*PremiumOrder, error) {
	o := &PremiumOrder{}
	var completedAt sql.NullTime
	err := d.conn.QueryRow(
		`SELECT id, order_no, telegram_user_id, telegram_username, target_username,
		        duration, amount_usdt, status, fragment_req_id, fragment_ref,
		        created_at, completed_at
		 FROM premium_orders
		 WHERE order_no=? AND status IN ('pending','paid','processing')
		 ORDER BY id DESC LIMIT 1`, orderNo,
	).Scan(&o.ID, &o.OrderNo, &o.TelegramUserID, &o.TelegramUsername,
		&o.TargetUsername, &o.Duration, &o.AmountUSDT,
		&o.Status, &o.FragmentReqID, &o.FragmentRef,
		&o.CreatedAt, &completedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o.CompletedAt = completedAt
	return o, nil
}

func (d *DB) GetUserRecentPremiumOrder(telegramUserID int64, minutes int) (*PremiumOrder, error) {
	o := &PremiumOrder{}
	var completedAt sql.NullTime
	err := d.conn.QueryRow(
		`SELECT id, order_no, telegram_user_id, telegram_username, target_username,
		        duration, amount_usdt, status, fragment_req_id, fragment_ref,
		        created_at, completed_at
		 FROM premium_orders
		 WHERE telegram_user_id=? AND status IN ('pending','paid','processing')
		   AND created_at > DATE_SUB(NOW(), INTERVAL ? MINUTE)
		 ORDER BY created_at DESC LIMIT 1`,
		telegramUserID, minutes,
	).Scan(&o.ID, &o.OrderNo, &o.TelegramUserID, &o.TelegramUsername,
		&o.TargetUsername, &o.Duration, &o.AmountUSDT,
		&o.Status, &o.FragmentReqID, &o.FragmentRef,
		&o.CreatedAt, &completedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o.CompletedAt = completedAt
	return o, nil
}

func (d *DB) GetPremiumOrdersInFulfillment() ([]*PremiumOrder, error) {
	rows, err := d.conn.Query(
		`SELECT id, order_no, telegram_user_id, telegram_username, target_username,
		        duration, amount_usdt, status, fragment_req_id, fragment_ref,
		        created_at, completed_at
		 FROM premium_orders WHERE status IN ('paid','processing')
		 ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var orders []*PremiumOrder
	for rows.Next() {
		o := &PremiumOrder{}
		var completedAt sql.NullTime
		if err := rows.Scan(&o.ID, &o.OrderNo, &o.TelegramUserID, &o.TelegramUsername,
			&o.TargetUsername, &o.Duration, &o.AmountUSDT,
			&o.Status, &o.FragmentReqID, &o.FragmentRef,
			&o.CreatedAt, &completedAt); err != nil {
			return nil, err
		}
		o.CompletedAt = completedAt
		orders = append(orders, o)
	}
	return orders, nil
}

func (d *DB) GetUserLatestPremiumOrder(telegramUserID int64) (*PremiumOrder, error) {
	o := &PremiumOrder{}
	var completedAt sql.NullTime
	err := d.conn.QueryRow(
		`SELECT id, order_no, telegram_user_id, telegram_username, target_username,
		        duration, amount_usdt, status, fragment_req_id, fragment_ref,
		        created_at, completed_at
		 FROM premium_orders
		 WHERE telegram_user_id=? AND status IN ('pending','paid','processing','completed','failed')
		 ORDER BY created_at DESC LIMIT 1`,
		telegramUserID,
	).Scan(&o.ID, &o.OrderNo, &o.TelegramUserID, &o.TelegramUsername,
		&o.TargetUsername, &o.Duration, &o.AmountUSDT,
		&o.Status, &o.FragmentReqID, &o.FragmentRef,
		&o.CreatedAt, &completedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o.CompletedAt = completedAt
	return o, nil
}

// ==================== deposit_orders（充值，与 Python bot 共享 ad_killer.deposit_orders） ====================

func (d *DB) CreateDepositOrder(userID int64, baseAmount float64) (*DepositOrder, error) {
	orderNo, err := d.allocateDepositOrderNo()
	if err != nil {
		return nil, err
	}

	payAmount := baseAmount + float64(orderNoInt(orderNo))/1000.0

	order := &DepositOrder{
		UserID:    userID,
		Amount:    baseAmount,
		OrderNo:   orderNo,
		PayAmount: payAmount,
		Status:    "pending",
	}

	// INSERT ... WHERE NOT EXISTS 原子分配，消除与 Python bot 的 TOCTOU 撞号窗口
	result, err := d.conn.Exec(
		`INSERT INTO deposit_orders (user_id, amount, expected_amount, order_no, pay_amount, status)
		 SELECT ?, ?, ?, ?, ?, 'pending'
		 WHERE NOT EXISTS (
		     SELECT 1 FROM deposit_orders WHERE order_no=? AND status='pending'
		 )`,
		order.UserID, order.Amount, order.Amount, order.OrderNo, order.PayAmount,
		order.OrderNo,
	)
	if err != nil {
		return nil, fmt.Errorf("创建充值订单失败: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return nil, fmt.Errorf("充值订单号冲突，请重试")
	}
	order.ID, _ = result.LastInsertId()

	log.Printf("[DB] 新充值订单: #%s user=%d amount=%.2f pay=%.3f\n",
		order.OrderNo, userID, baseAmount, payAmount)
	return order, nil
}

func (d *DB) GetPendingDeposits() ([]*DepositOrder, error) {
	rows, err := d.conn.Query(
		`SELECT id, user_id, amount, order_no, pay_amount, COALESCE(tx_hash,''), status, created_at
		 FROM deposit_orders WHERE status='pending'
		   AND created_at > NOW() - INTERVAL 30 MINUTE
		 ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var orders []*DepositOrder
	for rows.Next() {
		o := &DepositOrder{}
		if err := rows.Scan(&o.ID, &o.UserID, &o.Amount, &o.OrderNo, &o.PayAmount,
			&o.TxHash, &o.Status, &o.CreatedAt); err != nil {
			return nil, err
		}
		orders = append(orders, o)
	}
	return orders, nil
}

// ConfirmDeposit 确认充值（条件更新，防双机器人同时入账）
// 返回 true 表示本次确认成功，false 表示已被其他 bot 处理
func (d *DB) ConfirmDeposit(orderID int64, txHash string) (bool, error) {
	result, err := d.conn.Exec(
		`UPDATE deposit_orders SET status='confirmed', tx_hash=?, confirmed_at=NOW()
		 WHERE id=? AND status='pending'`, txHash, orderID,
	)
	if err != nil {
		return false, err
	}
	rows, _ := result.RowsAffected()
	return rows > 0, nil
}

// ConfirmAndCreditDeposit 在同一事务内完成"CAS 抢占确认订单 + 入账"。
// 返回 (won, newBalance, err)：won=false 表示订单已被其他实例处理，未入账。
// 与 ConfirmDeposit + AddWalletBalance 分离调用相比，避免中间失败导致订单已 confirmed 但余额未加。
func (d *DB) ConfirmAndCreditDeposit(orderID, userID int64, amount float64, txHash string) (bool, float64, error) {
	tx, err := d.conn.Begin()
	if err != nil {
		return false, 0, fmt.Errorf("开启事务失败: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.Exec(
		`UPDATE deposit_orders SET status='confirmed', tx_hash=?, confirmed_at=NOW()
		 WHERE id=? AND status='pending'`, txHash, orderID,
	)
	if err != nil {
		return false, 0, fmt.Errorf("确认订单失败: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		// 已被 Python bot 或另一个 Go 实例抢先确认，本次不入账
		return false, 0, nil
	}

	newBalance, err := AddWalletBalanceTx(tx, userID, amount, txHash)
	if err != nil {
		return false, 0, err
	}
	if err := tx.Commit(); err != nil {
		return false, 0, fmt.Errorf("提交事务失败: %w", err)
	}
	return true, newBalance, nil
}

func (d *DB) MarkDepositExpired(orderID int64) error {
	_, err := d.conn.Exec(
		`UPDATE deposit_orders SET status='expired'
		 WHERE id=? AND status='pending'`, orderID,
	)
	return err
}

// ==================== 订单号分配 ====================

func (d *DB) allocatePremiumOrderNo() (string, error) {
	// 随机尝试，避免顺序扫描导致的 TOCTOU 竞态（SELECT + INSERT 之间无锁）
	// 与 deposit_orders 的 Python bot 随机策略对齐
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	for attempt := 0; attempt < 50; attempt++ {
		no := fmt.Sprintf("%03d", rng.Intn(999)+1)
		var count int
		err := d.conn.QueryRow(
			`SELECT COUNT(*) FROM premium_orders WHERE order_no=? AND status IN ('pending','paid','processing')`,
			no,
		).Scan(&count)
		if err != nil {
			return "", err
		}
		if count == 0 {
			return no, nil
		}
	}
	// 随机全碰，退化为顺序扫描
	for i := 1; i < 1000; i++ {
		no := fmt.Sprintf("%03d", i)
		var count int
		err := d.conn.QueryRow(
			`SELECT COUNT(*) FROM premium_orders WHERE order_no=? AND status IN ('pending','paid','processing')`,
			no,
		).Scan(&count)
		if err != nil {
			return "", err
		}
		if count == 0 {
			return no, nil
		}
	}
	return "", fmt.Errorf("无可用 Premium 订单号")
}

func (d *DB) allocateDepositOrderNo() (string, error) {
	// 随机尝试，与 Python bot 的 random.randint(1,999) 对齐
	// 同时避免与 Python bot 竞争同一 order_no
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	for attempt := 0; attempt < 50; attempt++ {
		no := fmt.Sprintf("%03d", rng.Intn(999)+1)
		var count int
		err := d.conn.QueryRow(
			`SELECT COUNT(*) FROM deposit_orders WHERE order_no=? AND status='pending'`,
			no,
		).Scan(&count)
		if err != nil {
			return "", err
		}
		if count == 0 {
			return no, nil
		}
	}
	// 退化为顺序扫描
	for i := 1; i < 1000; i++ {
		no := fmt.Sprintf("%03d", i)
		var count int
		err := d.conn.QueryRow(
			`SELECT COUNT(*) FROM deposit_orders WHERE order_no=? AND status='pending'`,
			no,
		).Scan(&count)
		if err != nil {
			return "", err
		}
		if count == 0 {
			return no, nil
		}
	}
	return "", fmt.Errorf("无可用充值订单号")
}

func orderNoInt(s string) int {
	var n int
	fmt.Sscanf(s, "%d", &n)
	return n
}

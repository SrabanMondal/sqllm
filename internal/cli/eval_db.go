package cli

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "github.com/mattn/go-sqlite3"
)

func setupEvalSQLiteDB(path string) error {
	if path == "" {
		return fmt.Errorf("eval db path cannot be empty")
	}

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("failed to create eval db directory: %w", err)
	}

	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to reset eval db: %w", err)
	}

	db, err := sql.Open("sqlite3", path)
	if err != nil {
		return fmt.Errorf("failed to open eval db: %w", err)
	}
	defer db.Close()

	schemaSQL := `
PRAGMA foreign_keys = ON;

CREATE TABLE users (
	id INTEGER PRIMARY KEY,
	full_name TEXT NOT NULL,
	email TEXT NOT NULL UNIQUE,
	phone TEXT,
	created_at TEXT NOT NULL,
	loyalty_tier TEXT NOT NULL,
	referred_by_user_id INTEGER,
	last_login_at TEXT,
	is_active INTEGER NOT NULL DEFAULT 1,
	FOREIGN KEY(referred_by_user_id) REFERENCES users(id)
);

CREATE TABLE addresses (
	id INTEGER PRIMARY KEY,
	user_id INTEGER NOT NULL,
	address_type TEXT NOT NULL,
	line1 TEXT NOT NULL,
	line2 TEXT,
	city TEXT NOT NULL,
	state TEXT NOT NULL,
	postal_code TEXT NOT NULL,
	country TEXT NOT NULL,
	is_default INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	FOREIGN KEY(user_id) REFERENCES users(id)
);

CREATE TABLE suppliers (
	id INTEGER PRIMARY KEY,
	supplier_name TEXT NOT NULL,
	contact_email TEXT,
	contact_phone TEXT,
	country TEXT NOT NULL,
	rating REAL,
	is_active INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL
);

CREATE TABLE categories (
	id INTEGER PRIMARY KEY,
	category_name TEXT NOT NULL,
	parent_category_id INTEGER,
	is_active INTEGER NOT NULL DEFAULT 1,
	FOREIGN KEY(parent_category_id) REFERENCES categories(id)
);

CREATE TABLE products (
	id INTEGER PRIMARY KEY,
	sku TEXT NOT NULL UNIQUE,
	product_name TEXT NOT NULL,
	category_id INTEGER NOT NULL,
	base_price REAL NOT NULL,
	discontinued_at TEXT,
	weight_kg REAL,
	created_at TEXT NOT NULL,
	FOREIGN KEY(category_id) REFERENCES categories(id)
);

CREATE TABLE product_suppliers (
	product_id INTEGER NOT NULL,
	supplier_id INTEGER NOT NULL,
	supplier_sku TEXT NOT NULL,
	cost_price REAL NOT NULL,
	lead_time_days INTEGER NOT NULL,
	is_primary INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(product_id, supplier_id),
	FOREIGN KEY(product_id) REFERENCES products(id),
	FOREIGN KEY(supplier_id) REFERENCES suppliers(id)
);

CREATE TABLE inventory (
	id INTEGER PRIMARY KEY,
	product_id INTEGER NOT NULL UNIQUE,
	warehouse_code TEXT NOT NULL,
	stock_on_hand INTEGER NOT NULL,
	stock_reserved INTEGER NOT NULL,
	reorder_point INTEGER NOT NULL,
	restock_eta TEXT,
	last_counted_at TEXT NOT NULL,
	FOREIGN KEY(product_id) REFERENCES products(id)
);

CREATE TABLE orders (
	id INTEGER PRIMARY KEY,
	user_id INTEGER NOT NULL,
	status TEXT NOT NULL,
	shipping_address_id INTEGER,
	placed_at TEXT NOT NULL,
	cancelled_at TEXT,
	shipped_at TEXT,
	delivered_at TEXT,
	subtotal REAL NOT NULL,
	discount_total REAL NOT NULL,
	shipping_fee REAL NOT NULL,
	tax_total REAL NOT NULL,
	grand_total REAL NOT NULL,
	notes TEXT,
	FOREIGN KEY(user_id) REFERENCES users(id),
	FOREIGN KEY(shipping_address_id) REFERENCES addresses(id)
);

CREATE TABLE order_items (
	id INTEGER PRIMARY KEY,
	order_id INTEGER NOT NULL,
	product_id INTEGER NOT NULL,
	quantity INTEGER NOT NULL,
	unit_price REAL NOT NULL,
	discount_pct REAL,
	returned_at TEXT,
	FOREIGN KEY(order_id) REFERENCES orders(id),
	FOREIGN KEY(product_id) REFERENCES products(id)
);

CREATE TABLE payments (
	id INTEGER PRIMARY KEY,
	order_id INTEGER NOT NULL,
	payment_method TEXT NOT NULL,
	amount REAL NOT NULL,
	payment_status TEXT NOT NULL,
	paid_at TEXT,
	transaction_ref TEXT,
	FOREIGN KEY(order_id) REFERENCES orders(id)
);

CREATE TABLE shipments (
	id INTEGER PRIMARY KEY,
	order_id INTEGER NOT NULL UNIQUE,
	carrier TEXT NOT NULL,
	tracking_number TEXT,
	shipped_at TEXT NOT NULL,
	delivered_at TEXT,
	shipping_cost REAL NOT NULL,
	delivery_exception TEXT,
	FOREIGN KEY(order_id) REFERENCES orders(id)
);

CREATE TABLE reviews (
	id INTEGER PRIMARY KEY,
	user_id INTEGER NOT NULL,
	product_id INTEGER NOT NULL,
	order_id INTEGER,
	rating INTEGER NOT NULL CHECK(rating BETWEEN 1 AND 5),
	review_title TEXT,
	review_body TEXT,
	created_at TEXT NOT NULL,
	helpful_votes INTEGER NOT NULL DEFAULT 0,
	reported_at TEXT,
	FOREIGN KEY(user_id) REFERENCES users(id),
	FOREIGN KEY(product_id) REFERENCES products(id),
	FOREIGN KEY(order_id) REFERENCES orders(id)
);

CREATE TABLE coupons (
	id INTEGER PRIMARY KEY,
	coupon_code TEXT NOT NULL UNIQUE,
	description TEXT NOT NULL,
	discount_type TEXT NOT NULL,
	discount_value REAL NOT NULL,
	min_order_amount REAL,
	starts_at TEXT NOT NULL,
	ends_at TEXT NOT NULL,
	max_redemptions INTEGER
);

CREATE TABLE order_coupons (
	order_id INTEGER NOT NULL,
	coupon_id INTEGER NOT NULL,
	discount_amount REAL NOT NULL,
	applied_at TEXT NOT NULL,
	PRIMARY KEY(order_id, coupon_id),
	FOREIGN KEY(order_id) REFERENCES orders(id),
	FOREIGN KEY(coupon_id) REFERENCES coupons(id)
);
`

	if _, err := db.Exec(schemaSQL); err != nil {
		return fmt.Errorf("failed to initialize eval schema: %w", err)
	}

	seedSQL := `
WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 120
)
INSERT INTO users (
	id,
	full_name,
	email,
	phone,
	created_at,
	loyalty_tier,
	referred_by_user_id,
	last_login_at,
	is_active
)
SELECT
	n,
	'User ' || n,
	'user' || n || '@example.com',
	CASE WHEN n % 11 = 0 THEN NULL ELSE printf('+1-555-%04d', n) END,
	date('2025-01-01', '+' || (n % 420) || ' days'),
	CASE (n % 4)
		WHEN 0 THEN 'bronze'
		WHEN 1 THEN 'silver'
		WHEN 2 THEN 'gold'
		ELSE 'platinum'
	END,
	CASE WHEN n % 9 = 0 THEN NULL ELSE ((n + 17) % 120) + 1 END,
	CASE WHEN n % 13 = 0 THEN NULL ELSE datetime('2026-03-01', '-' || (n % 60) || ' days') END,
	CASE WHEN n % 20 = 0 THEN 0 ELSE 1 END
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 180
)
INSERT INTO addresses (
	id,
	user_id,
	address_type,
	line1,
	line2,
	city,
	state,
	postal_code,
	country,
	is_default,
	created_at
)
SELECT
	n,
	((n - 1) % 120) + 1,
	CASE WHEN n % 2 = 0 THEN 'shipping' ELSE 'billing' END,
	n || ' Market St',
	CASE WHEN n % 5 = 0 THEN NULL ELSE 'Apt ' || ((n % 40) + 1) END,
	CASE (n % 8)
		WHEN 0 THEN 'Seattle'
		WHEN 1 THEN 'Austin'
		WHEN 2 THEN 'Chicago'
		WHEN 3 THEN 'San Francisco'
		WHEN 4 THEN 'Denver'
		WHEN 5 THEN 'Miami'
		WHEN 6 THEN 'Toronto'
		ELSE 'London'
	END,
	CASE (n % 8)
		WHEN 0 THEN 'WA'
		WHEN 1 THEN 'TX'
		WHEN 2 THEN 'IL'
		WHEN 3 THEN 'CA'
		WHEN 4 THEN 'CO'
		WHEN 5 THEN 'FL'
		WHEN 6 THEN 'ON'
		ELSE 'LDN'
	END,
	printf('%05d', 10000 + n),
	CASE WHEN n % 8 IN (6, 7) THEN CASE WHEN n % 8 = 6 THEN 'Canada' ELSE 'UK' END ELSE 'USA' END,
	CASE WHEN n % 9 = 0 THEN 1 ELSE 0 END,
	date('2025-03-01', '+' || (n % 280) || ' days')
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 60
)
INSERT INTO suppliers (
	id,
	supplier_name,
	contact_email,
	contact_phone,
	country,
	rating,
	is_active,
	created_at
)
SELECT
	n,
	'Supplier ' || n,
	CASE WHEN n % 7 = 0 THEN NULL ELSE 'supplier' || n || '@vendor.com' END,
	CASE WHEN n % 10 = 0 THEN NULL ELSE printf('+1-800-%04d', n) END,
	CASE (n % 5)
		WHEN 0 THEN 'USA'
		WHEN 1 THEN 'Canada'
		WHEN 2 THEN 'Germany'
		WHEN 3 THEN 'India'
		ELSE 'Japan'
	END,
	CASE WHEN n % 9 = 0 THEN NULL ELSE ROUND(2.5 + ((n % 20) / 10.0), 2) END,
	CASE WHEN n % 13 = 0 THEN 0 ELSE 1 END,
	date('2024-01-01', '+' || (n % 600) || ' days')
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 50
)
INSERT INTO categories (id, category_name, parent_category_id, is_active)
SELECT
	n,
	'Category ' || n,
	CASE WHEN n <= 10 THEN NULL ELSE ((n - 1) % 10) + 1 END,
	CASE WHEN n % 12 = 0 THEN 0 ELSE 1 END
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 180
)
INSERT INTO products (
	id,
	sku,
	product_name,
	category_id,
	base_price,
	discontinued_at,
	weight_kg,
	created_at
)
SELECT
	n,
	'SKU-' || printf('%05d', n),
	'Product ' || n,
	((n - 1) % 50) + 1,
	ROUND(7.50 + ((n * 13) % 400) / 2.7, 2),
	CASE WHEN n % 17 = 0 THEN date('2026-02-01', '+' || (n % 45) || ' days') ELSE NULL END,
	CASE WHEN n % 14 = 0 THEN NULL ELSE ROUND(0.2 + ((n % 35) / 10.0), 2) END,
	date('2024-06-01', '+' || (n % 500) || ' days')
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 180
)
INSERT INTO product_suppliers (
	product_id,
	supplier_id,
	supplier_sku,
	cost_price,
	lead_time_days,
	is_primary
)
SELECT
	n,
	((n * 7) % 60) + 1,
	'SUP-' || printf('%03d', ((n * 7) % 60) + 1) || '-P' || printf('%05d', n),
	ROUND(4.00 + ((n * 11) % 300) / 8.3, 2),
	2 + (n % 15),
	1
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 20
)
INSERT INTO product_suppliers (
	product_id,
	supplier_id,
	supplier_sku,
	cost_price,
	lead_time_days,
	is_primary
)
SELECT
	n,
	CASE
		WHEN (((n * 7) % 60) + 1) = ((((n * 13) + 5) % 60) + 1)
		THEN (((((n * 13) + 5) % 60) + 1) % 60) + 1
		ELSE ((((n * 13) + 5) % 60) + 1)
	END,
	'SUP-' || printf('%03d', CASE
		WHEN (((n * 7) % 60) + 1) = ((((n * 13) + 5) % 60) + 1)
		THEN (((((n * 13) + 5) % 60) + 1) % 60) + 1
		ELSE ((((n * 13) + 5) % 60) + 1)
	END) || '-P' || printf('%05d', n) || '-B',
	ROUND(4.50 + ((n * 17) % 200) / 9.1, 2),
	3 + (n % 12),
	0
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 180
)
INSERT INTO inventory (
	id,
	product_id,
	warehouse_code,
	stock_on_hand,
	stock_reserved,
	reorder_point,
	restock_eta,
	last_counted_at
)
SELECT
	n,
	n,
	'WH-' || ((n % 5) + 1),
	((n * 11) % 220),
	CASE WHEN ((n * 11) % 220) = 0 THEN 0 ELSE (n % 15) END,
	20 + (n % 30),
	CASE
		WHEN ((n * 11) % 220) < (20 + (n % 30))
		THEN date('2026-04-01', '+' || (n % 30) || ' days')
		ELSE NULL
	END,
	date('2026-03-20', '-' || (n % 25) || ' days')
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 200
)
INSERT INTO orders (
	id,
	user_id,
	status,
	shipping_address_id,
	placed_at,
	cancelled_at,
	shipped_at,
	delivered_at,
	subtotal,
	discount_total,
	shipping_fee,
	tax_total,
	grand_total,
	notes
)
SELECT
	n,
	((n - 1) % 120) + 1,
	CASE (n % 10)
		WHEN 0 THEN 'cancelled'
		WHEN 1 THEN 'pending_payment'
		WHEN 2 THEN 'processing'
		WHEN 3 THEN 'shipped'
		WHEN 4 THEN 'delivered'
		WHEN 5 THEN 'delivered'
		WHEN 6 THEN 'completed'
		WHEN 7 THEN 'returned'
		WHEN 8 THEN 'completed'
		ELSE 'processing'
	END,
	CASE WHEN n % 12 = 0 THEN NULL ELSE ((n - 1) % 180) + 1 END,
	datetime('2026-01-01', '+' || (n % 90) || ' days', '+' || (n % 24) || ' hours'),
	CASE
		WHEN (n % 10) = 0
		THEN datetime('2026-01-01', '+' || (n % 90) || ' days', '+1 day')
		ELSE NULL
	END,
	CASE
		WHEN (n % 10) IN (3, 4, 5, 6, 7, 8)
		THEN datetime('2026-01-01', '+' || ((n % 90) + 2) || ' days')
		ELSE NULL
	END,
	CASE
		WHEN (n % 10) IN (4, 5, 6, 7, 8)
		THEN datetime('2026-01-01', '+' || ((n % 90) + 6) || ' days')
		ELSE NULL
	END,
	ROUND(25.00 + ((n % 15) * 12.75), 2),
	CASE WHEN n % 7 = 0 THEN ROUND(((n % 5) + 1) * 2.50, 2) ELSE 0.00 END,
	CASE WHEN n % 9 = 0 THEN 0.00 ELSE ROUND(4.99 + ((n % 4) * 1.50), 2) END,
	ROUND((25.00 + ((n % 15) * 12.75)) * 0.08, 2),
	ROUND(
		(25.00 + ((n % 15) * 12.75))
		- (CASE WHEN n % 7 = 0 THEN ((n % 5) + 1) * 2.50 ELSE 0.00 END)
		+ (CASE WHEN n % 9 = 0 THEN 0.00 ELSE (4.99 + ((n % 4) * 1.50)) END)
		+ ((25.00 + ((n % 15) * 12.75)) * 0.08),
	2),
	CASE WHEN n % 16 = 0 THEN 'Gift order' WHEN n % 22 = 0 THEN 'Address verification needed' ELSE NULL END
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 200
)
INSERT INTO order_items (
	id,
	order_id,
	product_id,
	quantity,
	unit_price,
	discount_pct,
	returned_at
)
SELECT
	n,
	n,
	((n * 3) % 180) + 1,
	1 + (n % 4),
	ROUND(8.00 + (((n * 5) % 90) * 1.10), 2),
	CASE WHEN n % 6 = 0 THEN CAST(((n % 3) * 5 + 5) AS REAL) ELSE NULL END,
	CASE WHEN n % 27 = 0 THEN date('2026-04-01', '-' || (n % 20) || ' days') ELSE NULL END
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 180
)
INSERT INTO payments (
	id,
	order_id,
	payment_method,
	amount,
	payment_status,
	paid_at,
	transaction_ref
)
SELECT
	n,
	n,
	CASE (n % 5)
		WHEN 0 THEN 'card'
		WHEN 1 THEN 'wallet'
		WHEN 2 THEN 'bank_transfer'
		WHEN 3 THEN 'cod'
		ELSE 'card'
	END,
	ROUND(15.00 + ((n % 20) * 10.50), 2),
	CASE
		WHEN n % 12 IN (0, 1) THEN 'failed'
		WHEN n % 12 = 2 THEN 'pending'
		ELSE 'paid'
	END,
	CASE WHEN n % 12 IN (0, 1, 2) THEN NULL ELSE datetime('2026-01-02', '+' || (n % 95) || ' days') END,
	CASE
		WHEN n % 12 = 2 THEN NULL
		ELSE 'TXN-' || printf('%07d', n)
	END
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 170
)
INSERT INTO shipments (
	id,
	order_id,
	carrier,
	tracking_number,
	shipped_at,
	delivered_at,
	shipping_cost,
	delivery_exception
)
SELECT
	n,
	n,
	CASE (n % 4)
		WHEN 0 THEN 'DHL'
		WHEN 1 THEN 'UPS'
		WHEN 2 THEN 'FedEx'
		ELSE 'USPS'
	END,
	CASE WHEN n % 14 = 0 THEN NULL ELSE 'TRK-' || printf('%08d', n) END,
	datetime('2026-01-03', '+' || (n % 90) || ' days'),
	CASE WHEN n % 8 IN (0, 1) THEN NULL ELSE datetime('2026-01-03', '+' || ((n % 90) + 3 + (n % 5)) || ' days') END,
	ROUND(3.75 + ((n % 10) * 1.10), 2),
	CASE
		WHEN n % 8 = 0 THEN 'lost_in_transit'
		WHEN n % 8 = 1 THEN 'address_not_found'
		ELSE NULL
	END
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 160
)
INSERT INTO reviews (
	id,
	user_id,
	product_id,
	order_id,
	rating,
	review_title,
	review_body,
	created_at,
	helpful_votes,
	reported_at
)
SELECT
	n,
	((n * 5) % 120) + 1,
	((n * 7) % 180) + 1,
	CASE WHEN n % 11 = 0 THEN NULL ELSE ((n - 1) % 200) + 1 END,
	CASE
		WHEN n % 20 = 0 THEN 1
		WHEN n % 6 = 0 THEN 2
		WHEN n % 5 = 0 THEN 3
		WHEN n % 4 = 0 THEN 4
		ELSE 5
	END,
	CASE WHEN n % 9 = 0 THEN NULL ELSE 'Review title ' || n END,
	CASE WHEN n % 7 = 0 THEN NULL ELSE 'Review body for product ' || (((n * 7) % 180) + 1) END,
	date('2026-01-10', '+' || (n % 85) || ' days'),
	n % 25,
	CASE
		WHEN (CASE
			WHEN n % 20 = 0 THEN 1
			WHEN n % 6 = 0 THEN 2
			WHEN n % 5 = 0 THEN 3
			WHEN n % 4 = 0 THEN 4
			ELSE 5
		END) <= 2 AND n % 3 = 0
		THEN date('2026-03-01', '+' || (n % 20) || ' days')
		ELSE NULL
	END
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 80
)
INSERT INTO coupons (
	id,
	coupon_code,
	description,
	discount_type,
	discount_value,
	min_order_amount,
	starts_at,
	ends_at,
	max_redemptions
)
SELECT
	n,
	'CPN' || printf('%04d', n),
	'Campaign coupon ' || n,
	CASE WHEN n % 2 = 0 THEN 'percent' ELSE 'fixed' END,
	CASE WHEN n % 2 = 0 THEN 5 + (n % 25) ELSE 3 + (n % 20) END,
	CASE WHEN n % 4 = 0 THEN NULL ELSE ROUND(25 + (n % 8) * 15, 2) END,
	date('2025-12-01', '+' || (n % 120) || ' days'),
	date('2026-06-01', '+' || (n % 90) || ' days'),
	CASE WHEN n % 5 = 0 THEN NULL ELSE 50 + (n % 150) END
FROM seq;

WITH RECURSIVE seq(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM seq WHERE n < 90
)
INSERT INTO order_coupons (
	order_id,
	coupon_id,
	discount_amount,
	applied_at
)
SELECT
	((n * 2 - 1) % 200) + 1,
	((n - 1) % 80) + 1,
	ROUND(2.00 + ((n % 10) * 1.25), 2),
	date('2026-01-05', '+' || (n % 90) || ' days')
FROM seq;
`

	if _, err := db.Exec(seedSQL); err != nil {
		return fmt.Errorf("failed to seed eval data: %w", err)
	}

	return nil
}

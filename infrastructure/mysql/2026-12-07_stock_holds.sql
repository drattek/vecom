-- Stock apartado por ventas sin entregar. Ver ADR 0014.
--
-- Ejecutar a mano contra la base de core-orchestrator. Requiere
-- 2026-11-25_sales_sync.sql y 2026-11-25_telegram_notifications.sql.
--
-- NO es re-ejecutable: MySQL no admite ADD COLUMN IF NOT EXISTS. Si una
-- sentencia responde "Duplicate column name", esa parte ya estaba aplicada y el
-- cliente se detiene ahí: ejecutar a mano las sentencias que sigan.

-- Cuándo se vio por primera vez la entrega o el "no entregado" de cada venta.
ALTER TABLE ecom_sales
    ADD COLUMN delivered_detected_at     DATETIME NULL AFTER external_updated_at,
    ADD COLUMN not_delivered_detected_at DATETIME NULL AFTER delivered_detected_at;

-- Cuándo empezó a leer el bridge la última sincronización de stock aplicada.
ALTER TABLE ecom_erp_sync_state
    ADD COLUMN last_applied_started_at DATETIME NULL AFTER last_completed_at;

-- Ventas que ya estaban entregadas o no entregadas: se cuentan desde su última
-- sincronización. Las entregadas se liberan con la siguiente sincronización de
-- stock; las no entregadas, 10 días después.
UPDATE ecom_sales s
JOIN ecom_channel_connections cc ON cc.id = s.connection_id
JOIN ecom_channels c ON c.id = cc.channel_id
SET s.delivered_detected_at = s.last_synced_at
WHERE s.delivered_detected_at IS NULL
  AND (s.shipping_status = 'delivered'
       OR (UPPER(c.code) = 'ODOO' AND s.shipping_status = 'shipped'));

UPDATE ecom_sales
SET not_delivered_detected_at = last_synced_at
WHERE not_delivered_detected_at IS NULL AND shipping_status = 'not_delivered';

-- Verificación rápida:
--   SHOW COLUMNS FROM ecom_sales LIKE '%detected_at';
--   SELECT feed_code, last_completed_at, last_applied_started_at FROM ecom_erp_sync_state;

-- Envío del stock disponible a los canales. Ver ADR 0014.
--
-- Ejecutar a mano contra la base de core-orchestrator, después de
-- 2026-12-07_stock_holds.sql. Es re-ejecutable. El envío queda APAGADO: se
-- activa desde Ventas → Stock apartado.

CREATE TABLE IF NOT EXISTS ecom_stock_hold_settings (
    id          TINYINT UNSIGNED NOT NULL,   -- una sola fila, id = 1
    is_enabled  TINYINT(1) NOT NULL DEFAULT 0,
    created_by  BIGINT UNSIGNED NULL,
    updated_by  BIGINT UNSIGNED NULL,
    created_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    deleted_at  TIMESTAMP NULL DEFAULT NULL,
    PRIMARY KEY (id)
) DEFAULT CHARSET = utf8mb4;

-- Una fila por producto: lo que se debe enviar y lo último que se envió.
-- Sin llave foránea a propósito: no depende del tipo de ecom_products.id.
CREATE TABLE IF NOT EXISTS ecom_stock_hold_pushes (
    id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    product_id        BIGINT UNSIGNED NOT NULL,
    target_signature  VARCHAR(500)  NOT NULL,
    pushed_signature  VARCHAR(500)  NOT NULL DEFAULT '0',
    attempts          INT UNSIGNED  NOT NULL DEFAULT 0,
    next_attempt_at   DATETIME      NULL,
    last_error        VARCHAR(1000) NULL,
    pushed_at         DATETIME      NULL,
    created_by        BIGINT UNSIGNED NULL,
    updated_by        BIGINT UNSIGNED NULL,
    created_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    deleted_at        TIMESTAMP NULL DEFAULT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_stock_hold_push_product (product_id)
) DEFAULT CHARSET = utf8mb4;

-- Verificación rápida:
--   SHOW TABLES LIKE 'ecom_stock_hold%';

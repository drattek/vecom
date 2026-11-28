-- Configuración de la sincronización automática de ventas desde el dashboard
-- (ADR 0010). Evita depender de variables de entorno del despliegue.
--
-- Ejecutar a mano contra la base de core-orchestrator. Es re-ejecutable.
-- Requiere 2026-11-25_sales_sync.sql.
--
-- No inserta ninguna fila a propósito: sin fila siguen mandando
-- SALES_SYNC_ENABLED y SALES_SYNC_INTERVAL_HOURS. La fila se crea al guardar
-- desde Ventas, y a partir de entonces manda lo guardado.

CREATE TABLE IF NOT EXISTS ecom_sale_sync_settings (
    id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    -- Siempre 1: el índice único impide una segunda fila.
    singleton_key     TINYINT UNSIGNED  NOT NULL DEFAULT 1,
    is_enabled        TINYINT(1)        NOT NULL DEFAULT 0,
    interval_minutes  SMALLINT UNSIGNED NOT NULL DEFAULT 240,
    created_by        BIGINT UNSIGNED NULL,
    updated_by        BIGINT UNSIGNED NULL,
    created_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    deleted_at        TIMESTAMP NULL DEFAULT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_sale_sync_settings_singleton (singleton_key),
    CONSTRAINT fk_sale_sync_settings_created_by FOREIGN KEY (created_by) REFERENCES ecom_api_user(id),
    CONSTRAINT fk_sale_sync_settings_updated_by FOREIGN KEY (updated_by) REFERENCES ecom_api_user(id)
);

-- Verificación rápida:
--   SHOW TABLES LIKE 'ecom_sale_sync_settings';

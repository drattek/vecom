-- Preguntas de compradores de MercadoLibre (solo lectura). Ver ADR 0013.
--
-- Ejecutar a mano contra la base de core-orchestrator, ANTES de desplegar la
-- versión que incluye "Ventas → Preguntas". Requiere las tablas de RBAC
-- (2026-11-18_rbac_roles_permissions.sql).
--
-- Es re-ejecutable: las tablas usan IF NOT EXISTS y los permisos son
-- idempotentes. IF NOT EXISTS no modifica una tabla que ya exista.
--
-- utf8mb4 se declara en cada tabla: la base hereda utf8mb3 y el texto de un
-- comprador puede traer emojis.

-- ---------------------------------------------------------------------------
-- 1) Preguntas. No se guardan datos del comprador.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS ecom_questions (
    id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    connection_id     BIGINT UNSIGNED NOT NULL,
    external_id       VARCHAR(64)   NOT NULL,
    item_external_id  VARCHAR(64)   NOT NULL,
    item_title        VARCHAR(255)  NULL,
    item_permalink    VARCHAR(500)  NULL,
    product_id        BIGINT UNSIGNED NULL,
    -- unanswered, answered, closed_unanswered, under_review, banned, deleted,
    -- disabled, unknown
    status            VARCHAR(20)   NOT NULL DEFAULT 'unknown',
    question_text     TEXT          NULL,
    answer_text       TEXT          NULL,
    asked_at          DATETIME      NOT NULL,
    answered_at       DATETIME      NULL,
    last_synced_at    DATETIME      NOT NULL,
    created_by        BIGINT UNSIGNED NULL,
    updated_by        BIGINT UNSIGNED NULL,
    created_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    deleted_at        TIMESTAMP NULL DEFAULT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_question_external (connection_id, external_id),
    KEY idx_question_status_date (status, asked_at),
    KEY idx_question_date (asked_at),
    KEY idx_question_created (created_at),
    CONSTRAINT fk_question_connection FOREIGN KEY (connection_id) REFERENCES ecom_channel_connections(id),
    CONSTRAINT fk_question_product FOREIGN KEY (product_id) REFERENCES ecom_products(id),
    CONSTRAINT fk_question_created_by FOREIGN KEY (created_by) REFERENCES ecom_api_user(id),
    CONSTRAINT fk_question_updated_by FOREIGN KEY (updated_by) REFERENCES ecom_api_user(id)
) DEFAULT CHARSET = utf8mb4;

-- ---------------------------------------------------------------------------
-- 2) Control del job, una fila por conexión. Mismas columnas que
--    ecom_sale_sync_state (comparten repositorio).
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS ecom_question_sync_state (
    id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    connection_id     BIGINT UNSIGNED NOT NULL,
    floor_at          DATETIME      NOT NULL,  -- la primera carga no trae respondidas anteriores
    cursor_at         DATETIME      NULL,      -- NULL = carga inicial pendiente
    lock_token        VARCHAR(64)   NULL,
    locked_until      DATETIME      NULL,
    last_started_at   DATETIME      NULL,
    last_finished_at  DATETIME      NULL,
    last_success_at   DATETIME      NULL,
    last_error        VARCHAR(1000) NULL,
    last_saved_count  INT           NOT NULL DEFAULT 0,
    last_failed_count INT           NOT NULL DEFAULT 0,
    created_by        BIGINT UNSIGNED NULL,
    updated_by        BIGINT UNSIGNED NULL,
    created_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    deleted_at        TIMESTAMP NULL DEFAULT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_question_sync_connection (connection_id),
    CONSTRAINT fk_question_sync_connection FOREIGN KEY (connection_id) REFERENCES ecom_channel_connections(id),
    CONSTRAINT fk_question_sync_created_by FOREIGN KEY (created_by) REFERENCES ecom_api_user(id),
    CONSTRAINT fk_question_sync_updated_by FOREIGN KEY (updated_by) REFERENCES ecom_api_user(id)
) DEFAULT CHARSET = utf8mb4;

-- ---------------------------------------------------------------------------
-- 3) Configuración desde el dashboard. Sin fila, la sincronización automática
--    está apagada. Mismas columnas que ecom_sale_sync_settings.
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS ecom_question_sync_settings (
    id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    -- Siempre 1: el índice único impide una segunda fila.
    singleton_key     TINYINT UNSIGNED  NOT NULL DEFAULT 1,
    is_enabled        TINYINT(1)        NOT NULL DEFAULT 0,
    interval_minutes  SMALLINT UNSIGNED NOT NULL DEFAULT 15,
    created_by        BIGINT UNSIGNED NULL,
    updated_by        BIGINT UNSIGNED NULL,
    created_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    deleted_at        TIMESTAMP NULL DEFAULT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_question_sync_settings_singleton (singleton_key),
    CONSTRAINT fk_question_settings_created_by FOREIGN KEY (created_by) REFERENCES ecom_api_user(id),
    CONSTRAINT fk_question_settings_updated_by FOREIGN KEY (updated_by) REFERENCES ecom_api_user(id)
) DEFAULT CHARSET = utf8mb4;

-- ---------------------------------------------------------------------------
-- 4) Permisos (RBAC, ADR 0009). Ningún rol existente los recibe solo: se
--    asignan en Configuración → Roles. admin tiene acceso por defecto.
-- ---------------------------------------------------------------------------
INSERT INTO ecom_permissions (resource, action, description) VALUES
    ('questions', 'view', 'Ver las preguntas de compradores'),
    ('questions', 'sync', 'Ejecutar "Sincronizar ahora" en la sección de preguntas')
ON DUPLICATE KEY UPDATE description = VALUES(description);

-- Verificación rápida:
--   SHOW TABLES LIKE 'ecom_question%';
--   SELECT * FROM ecom_permissions WHERE resource = 'questions';

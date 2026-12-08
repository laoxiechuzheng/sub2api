-- 扩大两张渠道监控表的 provider CHECK，将 Ollama Cloud 加入定制 255 的名单。
-- 保留全部 11 个旧 provider（含 kiro），typesafe 仍不属于监控 provider。
-- user_platform_quotas 与 composite_model_routes 的平台检查由应用层负责（迁移 242）。
--
-- 存量库：已记账的 255 不重跑，243 直接扩大名单。
-- 空库：243 先放行 kiro 和 ollama_cloud，随后 255 的 kiro 守卫跳过重建。
-- 对相同表中已验证且包含两种 provider 的约束跳过 DDL。新约束默认验证；零 DML。

DO $$
DECLARE
    monitor_constraint_def TEXT;
    monitor_constraint_validated BOOLEAN;
    template_constraint_def TEXT;
    template_constraint_validated BOOLEAN;
BEGIN
    SELECT pg_get_constraintdef(c.oid), c.convalidated
      INTO monitor_constraint_def, monitor_constraint_validated
      FROM pg_constraint c
     WHERE c.conrelid = to_regclass('channel_monitors')
       AND c.conname = 'channel_monitors_provider_check'
       AND c.contype = 'c';

    IF monitor_constraint_validated IS DISTINCT FROM TRUE
       OR position('''kiro''' IN monitor_constraint_def) = 0
       OR position('''ollama_cloud''' IN monitor_constraint_def) = 0 THEN
        ALTER TABLE channel_monitors
            DROP CONSTRAINT IF EXISTS channel_monitors_provider_check;
        ALTER TABLE channel_monitors
            ADD CONSTRAINT channel_monitors_provider_check
            CHECK (provider IN ('openai', 'anthropic', 'gemini', 'grok',
                                'antigravity', 'kiro', 'kimi', 'zhipu', 'deepseek', 'minimax',
                                'opencode_go', 'ollama_cloud'));
    END IF;

    SELECT pg_get_constraintdef(c.oid), c.convalidated
      INTO template_constraint_def, template_constraint_validated
      FROM pg_constraint c
     WHERE c.conrelid = to_regclass('channel_monitor_request_templates')
       AND c.conname = 'channel_monitor_request_templates_provider_check'
       AND c.contype = 'c';

    IF template_constraint_validated IS DISTINCT FROM TRUE
       OR position('''kiro''' IN template_constraint_def) = 0
       OR position('''ollama_cloud''' IN template_constraint_def) = 0 THEN
        ALTER TABLE channel_monitor_request_templates
            DROP CONSTRAINT IF EXISTS channel_monitor_request_templates_provider_check;
        ALTER TABLE channel_monitor_request_templates
            ADD CONSTRAINT channel_monitor_request_templates_provider_check
            CHECK (provider IN ('openai', 'anthropic', 'gemini', 'grok',
                                'antigravity', 'kiro', 'kimi', 'zhipu', 'deepseek', 'minimax',
                                'opencode_go', 'ollama_cloud'));
    END IF;
END $$;

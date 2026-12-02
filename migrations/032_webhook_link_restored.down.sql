SET lock_timeout = '3s';

ALTER TABLE webhook_deliveries DROP CONSTRAINT IF EXISTS ck_webhook_deliveries_event_valid;
ALTER TABLE webhook_deliveries
    ADD CONSTRAINT ck_webhook_deliveries_event_valid CHECK (
        event IN ('link.created', 'link.updated', 'link.deleted', 'link.banned', 'link.unbanned', 'webhook.ping')
    ) NOT VALID;
ALTER TABLE webhook_deliveries VALIDATE CONSTRAINT ck_webhook_deliveries_event_valid;

ALTER TABLE webhooks DROP CONSTRAINT IF EXISTS ck_webhooks_events_valid;
ALTER TABLE webhooks
    ADD CONSTRAINT ck_webhooks_events_valid CHECK (
        events <@ ARRAY['link.created', 'link.updated', 'link.deleted', 'link.banned', 'link.unbanned']::text[]
    ) NOT VALID;
ALTER TABLE webhooks VALIDATE CONSTRAINT ck_webhooks_events_valid;

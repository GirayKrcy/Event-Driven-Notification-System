-- Keyset pagination + filters on the list endpoint.
CREATE INDEX idx_notifications_created ON notifications (created_at DESC, id DESC);
CREATE INDEX idx_notifications_status_created ON notifications (status, created_at DESC, id DESC);
CREATE INDEX idx_notifications_channel_created ON notifications (channel, created_at DESC, id DESC);
CREATE EXTENSION IF NOT EXISTS timescaledb CASCADE;
--> statement-breakpoint
SELECT create_hypertable('card_prices', 'recorded_at');

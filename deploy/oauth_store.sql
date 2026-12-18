begin;
create schema relay_oauth;
revoke all on schema relay_oauth from public, anon, authenticated, service_role;
create role roblox_relay_oauth login noinherit nosuperuser nocreatedb nocreaterole noreplication nobypassrls connection limit 6;
grant usage on schema relay_oauth to roblox_relay_oauth;
create table relay_oauth.tokens (
    token_hash text primary key check (token_hash ~ '^[0-9a-f]{64}$'),
    kind text not null check (kind in ('access','refresh')),
    expires_at timestamptz not null
);
revoke all on table relay_oauth.tokens from public, anon, authenticated, service_role;
alter table relay_oauth.tokens enable row level security;
grant select, insert, delete on relay_oauth.tokens to roblox_relay_oauth;
create policy relay_read on relay_oauth.tokens for select to roblox_relay_oauth using (true);
create policy relay_issue on relay_oauth.tokens for insert to roblox_relay_oauth with check (true);
create policy relay_consume on relay_oauth.tokens for delete to roblox_relay_oauth using (true);
create index relay_oauth_tokens_expiry on relay_oauth.tokens (expires_at);
commit;

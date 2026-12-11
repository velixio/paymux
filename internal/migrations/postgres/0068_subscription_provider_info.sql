-- Provider-reported facts about a provider-managed subscription (auto-renew,
-- grace, end reason...), a JSON object of strings; NULL when none.
ALTER TABLE subscriptions ADD COLUMN provider_info TEXT;

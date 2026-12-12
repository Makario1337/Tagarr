-- New installs require the metadata API key by default. Installs that already exist keep the old default
-- ("lan": no key for clients on the local network) unless a mode was chosen.
INSERT OR IGNORE INTO settings(key, value)
SELECT 'metadata_auth', 'lan' WHERE EXISTS (SELECT 1 FROM users) OR EXISTS (SELECT 1 FROM artists);

-- Matches refused because the provider's entity was in Lidarr's library are merged now: retry them.
DELETE FROM match_attempts WHERE result LIKE '%in Lidarr''s library%';

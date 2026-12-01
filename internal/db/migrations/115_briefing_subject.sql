-- Briefing supersession: a watch that changes again, an alert that fires again — each repeated
-- report about the same thing filed its own briefing, so an unread one piled up under its newer
-- sibling and Today nagged with both. A briefing now carries the subject it reports on
-- (watch:<id>, tracker:<id>:<alert>); filing a new one supersedes the still-unread briefings of
-- the same subject, pointing each at the report that replaced it.
--                  briefings.subject       what this briefing reports on ('' = never superseded)
--                  briefings.superseded_by  the newer briefing that replaced it, when status='superseded'
ALTER TABLE briefings ADD COLUMN IF NOT EXISTS subject text NOT NULL DEFAULT '';
ALTER TABLE briefings ADD COLUMN IF NOT EXISTS superseded_by bigint;

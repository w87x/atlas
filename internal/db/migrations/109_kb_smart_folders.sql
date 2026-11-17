-- Smart folders, revived for the atlas port of the knowledge base: a folder marked smart carries a query
-- describing what belongs inside; the expand pass (kb.Expand, scheduled by kb.ExpandDue) asks the writing
-- model to propose pages for it from memory and creates the missing ones. prism re-examined smart folders
-- on the page-regen interval; here each folder sets its own cadence: refresh_every_h = 0 means it expands
-- only when asked from the UI, otherwise it re-expands itself at most every N hours.
ALTER TABLE kb_folders ADD COLUMN refresh_every_h int NOT NULL DEFAULT 0;

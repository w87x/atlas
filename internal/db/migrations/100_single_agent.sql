-- Single agent: drop the tables of the removed multi-agent machinery in one go.
-- Agents, profiles, souls, evolution, teams' work products (runbooks, decisions, standups, incidents,
-- promise reviews, trails, trust, repairs), crons/intents/jobs, trackers, mail accounts, knowledge base,
-- code workspaces/projects, folder maps and document ingestion chunks/sources are gone.
DROP TABLE IF EXISTS agent_profiles CASCADE;
DROP TABLE IF EXISTS soul_history CASCADE;
DROP TABLE IF EXISTS evolution_proposals CASCADE;
DROP TABLE IF EXISTS evolution_watch CASCADE;
DROP TABLE IF EXISTS mcp_agent_suggestions CASCADE;
DROP TABLE IF EXISTS work_items CASCADE;
DROP TABLE IF EXISTS task_meta CASCADE;
DROP TABLE IF EXISTS runbooks CASCADE;
DROP TABLE IF EXISTS decisions CASCADE;
DROP TABLE IF EXISTS review_log CASCADE;
DROP TABLE IF EXISTS incidents CASCADE;
DROP TABLE IF EXISTS standups CASCADE;
DROP TABLE IF EXISTS promise_reviews CASCADE;
DROP TABLE IF EXISTS trails CASCADE;
DROP TABLE IF EXISTS antibodies CASCADE;
DROP TABLE IF EXISTS trust CASCADE;
DROP TABLE IF EXISTS repairs CASCADE;
DROP TABLE IF EXISTS crons CASCADE;
DROP TABLE IF EXISTS intents CASCADE;
DROP TABLE IF EXISTS cron_history CASCADE;
DROP TABLE IF EXISTS job_proposals CASCADE;
DROP TABLE IF EXISTS trackers CASCADE;
DROP TABLE IF EXISTS tracker_rows CASCADE;
DROP TABLE IF EXISTS tracker_changes CASCADE;
DROP TABLE IF EXISTS tracker_runs CASCADE;
DROP TABLE IF EXISTS tracker_condition_state CASCADE;
DROP TABLE IF EXISTS mail_accounts CASCADE;
DROP TABLE IF EXISTS kb_folders CASCADE;
DROP TABLE IF EXISTS kb_pages CASCADE;
DROP TABLE IF EXISTS code_workspaces CASCADE;
DROP TABLE IF EXISTS code_projects CASCADE;
DROP TABLE IF EXISTS folder_maps CASCADE;
DROP TABLE IF EXISTS folder_map_entries CASCADE;
DROP TABLE IF EXISTS doc_sources CASCADE;
DROP TABLE IF EXISTS doc_chunks CASCADE;

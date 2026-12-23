-- Which AI provider wrote an explanation, so pages can say so. Empty means it
-- is costblame's own fixed wording.

ALTER TABLE blame_edges ADD COLUMN narrative_by TEXT NOT NULL DEFAULT '';

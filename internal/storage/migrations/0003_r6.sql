-- Rainbow Six 3 ladders (the Python service's games/r6_ladder.py): one row per account
-- and ladder (0 = every mode, 1-3 = SURVIVAL, TEAM SURVIVAL, SHARP SHOOTER).
-- Counters are running totals over finished matches; the rating is Tubisoft's
-- own Elo, not Ubisoft's formula. SQLite INTEGER columns are 64-bit: bigint.

CREATE TABLE r6_ladder (
    name_key    text COLLATE "C" NOT NULL REFERENCES accounts(name_key),
    ladder      bigint NOT NULL,
    rating      bigint NOT NULL,
    frag_score  bigint NOT NULL,
    kills       bigint NOT NULL,
    deaths      bigint NOT NULL,
    team_kills  bigint NOT NULL,
    rounds      bigint NOT NULL,
    team_rounds bigint NOT NULL,
    team_wins   bigint NOT NULL,
    seconds     bigint NOT NULL,
    matches     bigint NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (name_key, ladder)
);

CREATE INDEX r6_ladder_rank ON r6_ladder (ladder, rating);

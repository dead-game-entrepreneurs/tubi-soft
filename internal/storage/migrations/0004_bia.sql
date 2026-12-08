-- Brothers in Arms ladders: Road to Hill 30's versus totals (bia_ladder),
-- Earned in Blood's versus totals with the same columns (eib_ladder) and its
-- skirmish totals per account and board (eib_skirmish). The scoring rules
-- live in internal/games/bia and internal/games/eib.

CREATE TABLE bia_ladder (
    name_key     text COLLATE "C" PRIMARY KEY REFERENCES accounts(name_key),
    score        bigint NOT NULL,
    kills        bigint NOT NULL,
    deaths       bigint NOT NULL,
    fired        bigint NOT NULL,
    hits         bigint NOT NULL,
    ranked_rnds  bigint NOT NULL,
    ranked_wins  bigint NOT NULL,
    friend_rnds  bigint NOT NULL,
    friend_wins  bigint NOT NULL,
    ally_matches bigint NOT NULL,
    axis_matches bigint NOT NULL,
    play_time    bigint NOT NULL,
    matches      bigint NOT NULL,
    updated_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX bia_ladder_rank ON bia_ladder (score);

CREATE TABLE eib_ladder (
    name_key     text COLLATE "C" PRIMARY KEY REFERENCES accounts(name_key),
    score        bigint NOT NULL,
    kills        bigint NOT NULL,
    deaths       bigint NOT NULL,
    fired        bigint NOT NULL,
    hits         bigint NOT NULL,
    ranked_rnds  bigint NOT NULL,
    ranked_wins  bigint NOT NULL,
    friend_rnds  bigint NOT NULL,
    friend_wins  bigint NOT NULL,
    ally_matches bigint NOT NULL,
    axis_matches bigint NOT NULL,
    play_time    bigint NOT NULL,
    matches      bigint NOT NULL,
    updated_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX eib_ladder_rank ON eib_ladder (score);

CREATE TABLE eib_skirmish (
    name_key         text COLLATE "C" NOT NULL REFERENCES accounts(name_key),
    map_id           integer NOT NULL, -- the game mode (1-40), else the results' MAP_ID
    played           bigint NOT NULL,
    wins             bigint NOT NULL,
    allies           bigint NOT NULL,
    axis             bigint NOT NULL,
    kills            bigint NOT NULL,
    objectives       bigint NOT NULL,
    survivors        bigint NOT NULL,
    completion_best  bigint NOT NULL, -- largest single round
    completion_total bigint NOT NULL,
    best_time        bigint NOT NULL, -- largest single round
    hits             bigint NOT NULL,
    fired            bigint NOT NULL,
    def_kills        bigint NOT NULL,
    maps_reached     bigint NOT NULL,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (name_key, map_id)
);

-- Shared match-result ladder (the Python service's ladder.py): raw per-round
-- statistics reported by authenticated gameplay workers, scoped by product and
-- mode. Accounts are referenced by name_key. Text keys use the "C" collation so
-- board tie-breaks order code points, as SQLite's BINARY collation did.

CREATE TABLE ladder_events (
    worker     text COLLATE "C" NOT NULL,
    match_id   text COLLATE "C" NOT NULL,
    round_no   integer NOT NULL CHECK (round_no > 0),
    product    text COLLATE "C" NOT NULL,
    mode       text COLLATE "C" NOT NULL,
    digest     text NOT NULL,              -- hex SHA-256 of payload
    ranked     boolean NOT NULL,
    winner     smallint CHECK (winner IN (2, 3)), -- NULL: draw
    created_at timestamptz NOT NULL DEFAULT now(),
    payload    text NOT NULL,              -- canonical JSON document, byte for byte
    PRIMARY KEY (worker, match_id, round_no)
);

CREATE TABLE ladder_results (
    worker     text COLLATE "C" NOT NULL,
    match_id   text COLLATE "C" NOT NULL,
    round_no   integer NOT NULL,
    slot       smallint NOT NULL CHECK (slot BETWEEN 0 AND 15),
    account    text COLLATE "C" REFERENCES accounts(name_key), -- NULL: guest
    team       smallint NOT NULL CHECK (team IN (2, 3)),
    kills      integer NOT NULL CHECK (kills >= 0),
    deaths     integer NOT NULL CHECK (deaths >= 0),
    team_kills integer NOT NULL CHECK (team_kills >= 0),
    suicides   integer NOT NULL CHECK (suicides >= 0),
    shots      integer NOT NULL CHECK (shots >= 0),
    hits       integer NOT NULL CHECK (hits >= 0),
    play_ms    integer NOT NULL CHECK (play_ms >= 0),
    rounds_won integer NOT NULL CHECK (rounds_won >= 0),
    PRIMARY KEY (worker, match_id, round_no, slot),
    FOREIGN KEY (worker, match_id, round_no) REFERENCES ladder_events (worker, match_id, round_no)
);

CREATE INDEX ladder_account_results ON ladder_results (account);
CREATE INDEX ladder_event_boards ON ladder_events (product, ranked, mode);

-- Global account directory and social lists, shared by every title.
-- Keys use the "C" collation so ordering and LIKE compare code points, as the
-- Python service's SQLite (BINARY collation) did.

CREATE TABLE accounts (
    name_key      text COLLATE "C" PRIMARY KEY, -- casefolded name; imported values kept verbatim
    name          text NOT NULL,                -- display spelling
    salt          bytea NOT NULL,
    password_hash bytea NOT NULL,               -- scrypt N=16384 r=8 p=1, 32 bytes
    created_at    timestamptz NOT NULL DEFAULT now(), -- epoch 0: unknown (legacy import)
    last_login_at timestamptz
);

CREATE TABLE friends (
    owner        text COLLATE "C" NOT NULL REFERENCES accounts(name_key),
    friend       text COLLATE "C" NOT NULL REFERENCES accounts(name_key),
    friend_group text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (owner, friend)
);

CREATE TABLE ignores (
    owner      text COLLATE "C" NOT NULL REFERENCES accounts(name_key),
    ignored    text COLLATE "C" NOT NULL REFERENCES accounts(name_key),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (owner, ignored)
);

CREATE TABLE countries (
    name_key   text COLLATE "C" PRIMARY KEY REFERENCES accounts(name_key),
    country    text NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- The legacy 512-bit router key (PEM). Exactly one row.
CREATE TABLE router_keys (
    id         smallint PRIMARY KEY CHECK (id = 1),
    pem        text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

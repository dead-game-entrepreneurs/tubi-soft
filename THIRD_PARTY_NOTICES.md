# Third-party notices

## ubi-gs

The experimental GS reliable-datagram handshake in `internal/service/hostchannel` and `internal/protocol/srp`
was developed with reference to [ubi-gs](https://github.com/michal-kapala/ubi-gs),
which is distributed under the following license:

MIT License

Copyright (c) 2022 michal-kapala

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.

## Go standard library

The binaries are built with the Go toolchain and include the Go standard
library, Copyright 2009 The Go Authors, under a BSD-3-Clause license. The
container image ships that license at `/licenses/Go-LICENSE.txt`, next to this
file and the project's `LICENSE`.

## Go module dependencies

The container image contains three statically linked binaries. The table lists
the Go modules compiled into each, with the versions pinned in `go.mod`.
`tubisoft` is the game service, `tubisoft-admin` the maintenance command and
`tubisoft-import-sqlite` the one-time import from the Python service; only the
importer links the SQLite driver and its dependencies.

| Module | Version | License | Copyright | Linked into |
| --- | --- | --- | --- | --- |
| github.com/jackc/pgx/v5 | v5.13.0 | MIT | Copyright (c) 2013-2021 Jack Christensen | all three |
| github.com/jackc/pgpassfile | v1.0.0 | MIT | Copyright (c) 2019 Jack Christensen | all three |
| github.com/jackc/pgservicefile | v0.0.0-20240606120523-5a60cdf6a761 | MIT | Copyright (c) 2020 Jack Christensen | all three |
| github.com/jackc/puddle/v2 | v2.2.3 | MIT | Copyright (c) 2018 Jack Christensen | all three |
| golang.org/x/crypto | v0.60.0 | BSD-3-Clause, with Google's additional patent grant (`PATENTS`) | Copyright 2009 The Go Authors | all three |
| golang.org/x/text | v0.44.0 | BSD-3-Clause, with `PATENTS` grant | Copyright 2009 The Go Authors | all three |
| golang.org/x/sync | v0.25.0 | BSD-3-Clause, with `PATENTS` grant | Copyright 2009 The Go Authors | all three |
| golang.org/x/sys | v0.50.0 | BSD-3-Clause, with `PATENTS` grant | Copyright 2009 The Go Authors | tubisoft-import-sqlite |
| modernc.org/sqlite | v1.64.0 | BSD-3-Clause | Copyright (c) 2017 The Sqlite Authors | tubisoft-import-sqlite |
| modernc.org/libc | v1.80.1 | BSD-3-Clause (see below for code it carries) | Copyright (c) 2017 The Libc Authors | tubisoft-import-sqlite |
| modernc.org/mathutil | v1.7.1 | BSD-3-Clause | Copyright (c) 2014 The mathutil Authors | tubisoft-import-sqlite |
| modernc.org/memory | v1.12.1 | BSD-3-Clause (see below) | Copyright (c) 2017 The Memory Authors | tubisoft-import-sqlite |
| github.com/remyoudompheng/bigfft | v0.0.0-20230129092748-24d4a6f8daec | BSD-3-Clause | Copyright (c) 2012 The Go Authors | tubisoft-import-sqlite |
| github.com/google/uuid | v1.6.0 | BSD-3-Clause | Copyright (c) 2009,2014 Google Inc. | tubisoft-import-sqlite |
| github.com/dustin/go-humanize | v1.1.0 | MIT | Copyright (c) 2005-2008 Dustin Sallings | tubisoft-import-sqlite |

`go.mod` also lists github.com/mattn/go-isatty v0.0.24 (MIT, Copyright (c)
Yasuhiro MATSUMOTO) and github.com/ncruces/go-strftime v1.1.0 (MIT, Copyright
(c) 2022 Nuno Cruces) as indirect dependencies of the SQLite driver. Neither is
compiled into the Linux binaries in the image (`go list -deps` for each command).

Code carried inside the importer's dependencies:

- **SQLite** (in modernc.org/sqlite, translated from the C amalgamation) is in
  the public domain.
- **musl libc** (in modernc.org/libc) is MIT, Copyright © 2005-2020 Rich
  Felker, et al. Parts derive from other permissively licensed works, including
  the TRE regular expression library (Copyright © 2001-2008 Ville Laurikari,
  2-clause BSD) and math library code by Sun Microsystems, David Schultz,
  Steven G. Kargl, Bruce D. Evans, Stephen L. Moshier and Arm Limited; the
  module's `LICENSE-3RD-PARTY.md` reproduces musl's full copyright file.
- modernc.org/libc also carries code from the Go project (BSD-3-Clause,
  Copyright (c) 2009 The Go Authors), go-netdb (MIT, Copyright (c) 2012
  Dominik Honnef) and NixOS/nixpkgs (MIT, Copyright (c) 2003-2025 Eelco
  Dolstra and the Nixpkgs/NixOS contributors).
- modernc.org/memory carries code from the Go project (BSD-3-Clause, Copyright
  (c) 2009 The Go Authors) and mmap-go (BSD-3-Clause, Copyright (c) 2011, Evan
  Shaw).

### MIT license text

The MIT-licensed modules above use this text with their own copyright line:

Permission is hereby granted, free of charge, to any person obtaining
a copy of this software and associated documentation files (the
"Software"), to deal in the Software without restriction, including
without limitation the rights to use, copy, modify, merge, publish,
distribute, sublicense, and/or sell copies of the Software, and to
permit persons to whom the Software is furnished to do so, subject to
the following conditions:

The above copyright notice and this permission notice shall be
included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND
NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE
LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION
OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION
WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

### BSD-3-Clause license text

The BSD-licensed modules above use this text with their own copyright line.
In the third condition, golang.org/x/* names "Google LLC"; bigfft, google/uuid
and the Go code in modernc.org/libc name "Google Inc."; modernc.org/libc,
mathutil and memory say "the names of the authors"; modernc.org/sqlite and
mmap-go say "the copyright holder".

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are
met:

   * Redistributions of source code must retain the above copyright
notice, this list of conditions and the following disclaimer.
   * Redistributions in binary form must reproduce the above
copyright notice, this list of conditions and the following disclaimer
in the documentation and/or other materials provided with the
distribution.
   * Neither the name of Google LLC nor the names of its
contributors may be used to endorse or promote products derived from
this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
"AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.

### Additional patent grant for golang.org/x modules

The golang.org/x modules ship Google's "Additional IP Rights Grant (Patents)",
the same grant that accompanies the Go standard library. It gives a
royalty-free patent license for the Go project's implementation, which
terminates for anyone who brings patent litigation alleging that the
implementation infringes a patent.

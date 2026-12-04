# Issue #111 legacy compatibility fixture

The three synthetic files under `legacy-v1.1.0/` were copied byte-for-byte from
the output of a one-time offline generator outside FlashClaw.
`TestLegacyEncodingAndUnreadOffset/generated_v1_1_0` requires all three files.
The parent test also checks hand-authored format expectations.

| File | SHA-256 |
| --- | --- |
| `q.diskqueue.000000.dat` | `0cd63a55fdd47bcfdc7d1e8c39ff5e09fba256f8607b17a4fc311f87f1b5691d` |
| `q.diskqueue.000001.dat` | `18c94c2038ce407f63eb5d7990e64b0a430c7cd8ebb5cd5cee7c5b047e508b35` |
| `q.diskqueue.meta.dat` | `2f7f7eae971fb3ff3bec32427b8bd20d01c2888316cc28a1bbf899f363c4a799` |

On a separate copy, the legacy v1.1.0 queue read all three remaining messages
in order: `bbbb`, `longer`, then `z`.

## Generation protocol

Generate the fixture separately in a disposable directory outside FlashClaw.
Use a verified local cache containing `github.com/nsqio/go-diskqueue v1.1.0`
and an installed Go toolchain. Use an isolated module with that exact dependency
and the following checksums. Run the generator offline with `GOPROXY=off`,
`GOSUMDB=off`, `GOTOOLCHAIN=local`, and `GOWORK=off`.

```text
github.com/nsqio/go-diskqueue v1.1.0 h1:r0dJ0DMXT3+2mOq+79cvCjnhoBxyGC2S9O+OjQrpe4Q=
github.com/nsqio/go-diskqueue v1.1.0/go.mod h1:INuJIxl4ayUsyoNtHL5+9MFPDfSZ0zY93hNY6vhBRsI=
```

In an empty output directory, open a legacy queue named `q` with a 16-byte
segment limit, message sizes 1 through 64, sync count 1, a one-hour sync timeout,
and a no-op logger. Use the public API to put `aaa`, `bbbb`, `longer`, and `z`
in that order. Read and verify just `aaa` from `ReadChan` with a bounded
timeout. Check that depth is 3, then close and check the close error.

Record SHA-256 hashes of the generated files. Reopen a separate copy with the
same v1.1.0 settings, read `bbbb`, `longer`, and `z` in order, and verify
zero depth and a successful close. Keep the original generated files
byte-for-byte and place them in `legacy-v1.1.0/`:

- `q.diskqueue.000000.dat` contains the frames for `aaa` and `bbbb` (15 bytes).
- `q.diskqueue.000001.dat` contains the frames for `longer` and `z` (15 bytes).
- `q.diskqueue.meta.dat` contains `3\n0,7\n1,15\n` with LF line endings.

The regression test compares the built-in queue's output to these files and
opens a temporary copy to verify unread ordering and a second reopen.
Keep the generator module and its dependency outside FlashClaw.

## Integrated source and compatibility

- Original attachment SHA-256: `d9eba04f6b4349ae016e578fbe6c9637cbf0da8a354072a373b4e4e0107e341f`
- Revised integrated `diskqueue.go` SHA-256: `501295d67c32ec6253af3e876b9b002dfcb18a1dddf2c08fb19b539daf9489ca`

The integrated queue opens healthy legacy files with verifiable frame boundaries.
Both saved cursors are checked before startup recovery can adopt newer segments.
A cursor beyond physical EOF, including a saved write cursor in a possibly
truncated active tail, causes an open error and leaves files intact. A truncated
unread frame can still be quarantined after startup when both cursors are valid.

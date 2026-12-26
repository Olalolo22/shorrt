# Why it's built this way

What we had to decide, what we picked, what it costs us, and what we saw when we tested it.

The picture we designed for: **three copies of the server share one store, and any of them can be killed at any moment.**

| | We picked | We gave up |
|---|---|---|
| [1. Short codes](#1-short-codes) | Random | Same URL always giving the same code |
| [2. Redirects](#2-redirects) | Browser remembers nothing (302) | Free speed from the browser |
| [3. Counting clicks](#3-counting-clicks) | Write to a local file, send in batches | Simplicity, and totals up to the second |
| [4. What a click survives](#4-what-a-click-survives) | A server crash | About a second of clicks in a power cut |
| [5. When the store is down](#5-when-the-store-is-down) | An honest error | Links working during an outage |
| [6. Talking to the store](#6-talking-to-the-store) | Eight Redis commands, by hand | A ready-made library |

---

## 1. Short codes

**The question:** how do three servers make codes without ever giving two links the same one?

| Option | Good | Bad |
|---|---|---|
| Shared counter, scrambled | No clashes by design | Everyone depends on it. If a crash rewinds it, codes repeat |
| **Random, 7 characters** | Servers don't need to talk to each other | Must check for a clash on every save |
| Hash of the URL | Same URL, same code | Two people can't have separate counts, and it still clashes |

**We picked random.** The store saves a link only if the code is free, in a single step, so two servers can't both win.

**What we nearly did:** combine random with the counter. It works, but the counter can rewind, so you need the "only if free" check anyway. Once you have that check, random is already safe, and the counter is just an extra trip to the store and one more thing to break.

**What we saw:** there are about 3.5 trillion codes. The maths says the first million links have a 13.2% chance of even one clash. We made a million codes 1,000 times over, and 124 of those rounds (12.4%) had one. When it happens, we draw again.

**Two small traps:**

- The usual way to turn random bytes into letters makes some letters come up more often than others. We throw away the bytes that cause it.
- `healthz`, a common name for a health page, has seven letters. That makes it a valid short code. Ours lives at `/-/health`, because a code can't contain a dash.

## 2. Redirects

**The question:** should the browser remember where a link goes?

| Option | Good | Bad |
|---|---|---|
| **Nothing (302)** | Every click reaches us, and links could be edited later | We carry all the traffic |
| For good (301) | Fast and cheap | Repeat clicks can skip us, so counts are too low |
| For 60 seconds | Softens spikes | Counts slightly low |

**We picked 302**, plus a note telling browsers not to store it. Exact counts are the whole point of decision 3, and there's no use counting perfectly if the clicks never reach us.

## 3. Counting clicks

**The question:** how do you count every click without making visitors wait?

| Option | Good | Bad |
|---|---|---|
| Add one in the store, then redirect | Simple and exact | Every visitor waits for a second trip to the store |
| Hold clicks in memory, send each second | Very fast | Kill the server and they're gone |
| **Write to a local file, send in batches** | Fast, and survives a crash | The most code, and totals run a second or two behind |

**We picked the file.** Databases protect their own writes the same way: write down what you're about to do before you do it.

**How it stays exact.** Each batch is its own small file with a number. The store keeps the last number it took from each server, and it changes that number and the totals in one step. If a batch arrives again, the store has seen the number and skips it.

**Is it worth the extra code?** We compared it with the simplest version, with 32 visitors clicking at once:

| | Simplest version | Local file |
|---|---|---|
| Store on the same machine | about 29,000 redirects/s, typically 0.96 ms | about 39,000 redirects/s, typically 0.72 ms |
| Store with 1 ms of network delay | about 7,700 redirects/s, typically 4.1 ms | about 14,000 redirects/s, typically 2.2 ms |

If the store is on the same machine, the gain is modest and the simple version would be fine for most people. Once there's a network in between, it nearly doubles, because each click makes one trip instead of two.

## 4. What a click survives

**The question:** when is a click "written down"?

Handing it to the operating system survives our program being killed. It doesn't survive the power going out, because the bytes may not have reached the disk yet. For that you have to wait for the disk.

| Option | Survives | Cost per click, measured |
|---|---|---|
| **Hand it to the system, flush to disk every second** | A server crash. A power cut loses about a second | 0.0004 ms |
| Wait for the disk every time | A power cut too | 0.107 ms, about 300 times more |

**We picked the first one.** Losing a second of clicks in a rare power cut seemed cheaper than slowing down every click.

**What surprised us:** waiting for the disk was cheaper than we expected. A tenth of a millisecond is small next to a 0.72 ms redirect. This was a cloud machine though, and a laptop's disk may be a lot slower. If it's this quick on real hardware, this decision is worth another look.

## 5. When the store is down

**The question:** what do visitors see?

| Option | Good | Bad |
|---|---|---|
| **An error** | Simple, never wrong | Every link is down until the store is back |
| Answer from memory | Popular links keep working | Rare ones fail, deleted ones live on |
| Full copy on every server | Everything keeps working | Three copies to keep in sync |

**We picked the error.** It has to be the right one, though: "temporarily unavailable, try again" (503), never "no such link" (404). A search engine that sees a 404 may drop the link. During the long crash test, 51,435 requests hit a dead store and not one was told its link didn't exist.

**The cost is real:** the store is the one thing that takes everything down with it.

## 6. Talking to the store

We speak Redis's language to the store, and we wrote that part ourselves instead of using a library. It keeps us honest about what we need, which is **eight commands**: `PING`, `GET`, `SET` (with `NX`), `INCRBY`, `WATCH`, `UNWATCH`, `MULTI`, `EXEC`.

Anything that answers those eight can be the store. So swapping Redis for our own means changing an address, not the code.

---

## What we saw when we broke it

**The crash test.** Three servers, 24 visitors clicking nonstop, `kill -9` at random moments, and the store killed too on every third round. At the end, we compare what visitors received with what was counted, link by link.

| | |
|---|---|
| Server kills | 60 |
| Store kills | 20 |
| Redirects received | 1,914,186 |
| Clicks counted | 1,914,186 |
| Lost | **0** |
| Counted twice | **0** |

**Then we checked that the tests can fail.** We removed the safeguards one at a time:

| We removed | What went wrong |
|---|---|
| The file (clicks held in memory) | 27,135 of 173,825 clicks lost in 6 kills |
| The batch number | The same batch sent three times counted three times |
| The guard against a late first try | 1,000 clicks became 2,000 |
| Carrying on the numbering after a restart | 15 clicks counted as 3, because the store took new batches for old ones |
| The checksum covering the length | A run of zeros, which a power cut can leave behind, was read as 819 clicks |
| Cutting off half-written records | After a full disk, 3 good clicks became unreadable |

The late first try is the sneaky one. A batch gets stuck on the network, we give up and send it again, that works, and *then* the first one turns up. Checking the number beforehand isn't enough. The store has to refuse the write if the number changed since we looked, and that's what `WATCH` does.

## Smaller calls

- **If the disk is full, the visitor still gets through.** A missed count beats a dead link. Missed clicks get reported in the server's log.
- **Only real visits count.** `HEAD` requests, which some link checkers use, don't. Bots that open the link normally still do.
- **One folder per server.** A second server that tries to use the same folder refuses to start.
- **Visitors wait half a second at most for the store.** After that they get the error. Sending batches has its own connection, so it can't hold visitors up.

## What the C store has to get right

Building this told us what to ask of the next project:

1. **The eight commands**, spelled exactly the way Redis does.
2. **`MULTI`/`EXEC` is all or nothing, even in a crash.** Half a batch breaks the count.
3. **`WATCH` works**, or late batches count twice.
4. **Say "loading" until the data is back.** Our tests caught Redis accepting connections before it had finished reading its files. A store that answered "no such key" at that point would turn every link into a false 404.
5. **Only say "OK" once the write would survive a crash.** We delete our file as soon as the store says OK. How much the store may lose in a power cut is the first decision of round 2.

## What we haven't covered

- **Real power cuts.** We tested damaged and cut-off files, not pulling the plug.
- **Abuse.** No rate limit, and no check for scam links. Don't put this on the open internet as it is.
- **Private stats.** Anyone with a short code can see its count.

## How we measured

One cloud machine with 2 cores, Linux, Go 1.27.5 and Redis 7.0.15. The servers, the store and the fake visitors all shared it, so read the speeds as a comparison, not a record. The tables show the average of two runs. The commands to repeat them are in the [README](README.md), plus two more:

```sh
CLASH=1 go test ./internal/code -run Clash -v    # the clash estimate, about a minute and a half
go test ./internal/clicklog -run xxx -bench .    # the cost of waiting for the disk
```

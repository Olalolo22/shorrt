# shorrt

A URL shortener where you can kill any server, at any moment, and no click goes missing.

Making short links is the easy part. The hard part is counting clicks properly when things break: a server dies halfway through a request, the store goes down, a message arrives twice. That is what this project is about.

We ran three servers under heavy traffic and killed them 60 times with `kill -9`, taking the store down 20 times along the way. Out of 1,914,186 redirects, **0 clicks were lost and 0 were counted twice.**

**Why it's built this way: [DECISIONS.md](DECISIONS.md)**

## Try it

You need Go 1.25 or newer, and Redis for now. (Later, Redis gets swapped for our own store, written in C.)

```sh
git clone https://github.com/Olalolo22/shorrt && cd shorrt
redis-server --appendonly yes &
go run ./cmd/shorrt
```

In another terminal, make a link:

```sh
curl -d '{"url":"https://example.com"}' localhost:8080/links
```

Open the `short_url` you get back, then see its clicks (they show up within a second or two):

```sh
curl localhost:8080/links/YOUR_CODE
```

To run more copies, give each one its own port and its own data folder:

```sh
go run ./cmd/shorrt -addr 127.0.0.1:8081 -data data2
```

## What happens when someone clicks

1. The server asks the store where the link goes.
2. It writes the click into a small file on its own disk.
3. It sends the visitor on their way.
4. Once a second, in the background, it sends its clicks to the store as a numbered batch.

If the server dies after step 2, the click is still in the file, and it gets sent when the server comes back. If a batch gets sent twice, the store sees a number it already has and ignores it.

## Kill it yourself

```sh
go test ./...                                    # everything, including a short crash test
KILLS=60 go test ./test -run Kill -v             # the long one, about a minute and a half
COMPARE=1 go test ./test -run Compare -v         # our click log against the simplest version
```

The tests start their own Redis, so they won't touch yours.

## What's where

| Folder | What it does |
|---|---|
| `cmd/shorrt` | Starts a server |
| `internal/code` | Makes the random codes |
| `internal/resp` | Talks to the store, written from scratch |
| `internal/store` | Saves links and adds up clicks, exactly once |
| `internal/clicklog` | The files on disk that keep clicks safe |
| `internal/server` | The web side |
| `test` | The crash test and the comparison |

Tested on Linux, so WSL should be fine too. It compiles for macOS, but we haven't run it there. There are no outside packages.

# **grab-web (go)**

tiny web ui for yt-dlp, built for locally host on termux

- [**grab-web (go)**](#grab-web-go)
  - [get the code](#get-the-code)
  - [requirements + build (termux)](#requirements--build-termux)
  - [run](#run)
  - [update](#update)
  - [see also](#see-also)

## get the code
```shell
git clone https://github.com/USER/grab-web--go
cd grab-web--go
```

## requirements + build (termux)

```shell
pkg install golang yt-dlp ffmpeg
go build -ldflags "-s -w" -o grab-web .
```
the web ui is embedded, so `grab-web` is a single file

## run
```shell
./grab-web
```
open `http://localhost:8787`\
localhost can also be tailscale ip

restart:
```shell
pkill -x grab-web
./grab-web
```

## update

`git pull` then build again

## see also
- [@js](https://github.com/aitji/grab-web/tree/@js), grab-web but in javascript

protect by `MIT License`
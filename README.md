# **grab-web (js)**

tiny web ui for yt-dlp, built for locally host on termux

- [**grab-web (js)**](#grab-web-js)
  - [get the code](#get-the-code)
  - [requirements (termux)](#requirements-termux)
  - [run](#run)
  - [update](#update)
  - [see also](#see-also)

## get the code
```shell
git clone https://github.com/USER/grab-web--js
cd grab-web--js
```

## requirements (termux)

```shell
pkg install nodejs yt-dlp ffmpeg
```

<sub>
no `npm install` needed, zero dependencies
</sub>

## run
```shell
node server.js
```
open `http://localhost:8787`\
localhost can also be tailscale ip

restart:
```shell
pkill -f 'node server.js'
node server.js
```

## update

`git pull` then run again

## see also
- [@go](https://github.com/aitji/grab-web/tree/@go), grab-web but in go, lighter than js

protect by `MIT License`
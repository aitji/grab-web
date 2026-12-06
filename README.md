# grab-web (go)

tiny web ui for yt-dlp, built for locally host on termux.\
this is go port, it lighter than js

## build + run (termux)
```shell
pkg install golang yt-dlp ffmpeg zip
go build -ldflags "-s -w" -o grab-web .
./grab-web
```

open `http://localhost:8787` (localhost can also be tailscale ip)

```shell
pkill -x grab-web
./grab-web
```

protect by `MIT License`
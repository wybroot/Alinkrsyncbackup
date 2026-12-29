FROM scratch
COPY rootfs/ /
ENV TZ=Asia/Shanghai HOME=/data PATH=/usr/bin GOMAXPROCS=1 GOMEMLIMIT=120MiB
USER 41808:41808
WORKDIR /data
ENTRYPOINT ["/usr/bin/alinkbackup"]

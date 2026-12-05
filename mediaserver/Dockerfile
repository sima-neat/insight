FROM bluenviron/mediamtx:1.14.0@sha256:206139c58377b7544d6ef63f8af86bcf46b9e89262aaa6f7513e1347dbab7d36 AS rtsp
FROM alpine:3.23 AS publisher
RUN apk add --no-cache build-base curl patch xz zlib-dev
ARG BUILD_JOBS=4
WORKDIR /build
COPY ffmpeg-readrate.patch /build/
RUN curl -fsSLO https://ffmpeg.org/releases/ffmpeg-8.0.1.tar.xz \
    && echo "05ee0b03119b45c0bdb4df654b96802e909e0a752f72e4fe3794f487229e5a41  ffmpeg-8.0.1.tar.xz" | sha256sum -c - \
    && tar -xf ffmpeg-8.0.1.tar.xz \
    && cd ffmpeg-8.0.1 \
    && patch -p1 < ../ffmpeg-readrate.patch \
    && ./configure --disable-everything --disable-doc --disable-debug --disable-x86asm \
        --disable-ffprobe --enable-ffmpeg --enable-zlib --enable-protocol=file,pipe,tcp,rtp,udp \
        --enable-demuxer=mov,matroska,avi --enable-muxer=rtsp,rtp,mpjpeg,framecrc \
        --enable-parser=h264,hevc,mjpeg --enable-decoder=h264,hevc,mjpeg \
        --enable-bsf=h264_mp4toannexb,hevc_mp4toannexb,extract_extradata \
    && make -j"${BUILD_JOBS}" ffmpeg

FROM alpine:3.23

RUN apk add --no-cache ca-certificates ffmpeg py3-paho-mqtt zlib \
    && addgroup -g 10001 media \
    && adduser -D -H -u 10001 -G media media
COPY --from=rtsp /mediamtx /usr/local/bin/mediamtx
COPY --from=publisher /build/ffmpeg-8.0.1/ffmpeg /usr/local/bin/ffmpeg-pacer
COPY server.py mediamtx.yml /opt/mediaserver/

ARG VERSION=dev
ENV MEDIASERVER_VERSION=${VERSION} PYTHONUNBUFFERED=1 \
    MEDIASERVER_PUBLISHER_FFMPEG=/usr/local/bin/ffmpeg-pacer
LABEL org.opencontainers.image.source="https://github.com/sima-neat/insight" \
      org.opencontainers.image.title="Insight mediaserver"

USER 10001:10001
EXPOSE 8554/tcp 8088/tcp
ENTRYPOINT ["python3", "/opt/mediaserver/server.py"]

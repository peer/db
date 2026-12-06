ARG ELASTIC_VERSION=7.17.9

FROM elasticsearch:$ELASTIC_VERSION

ARG ELASTIC_VERSION

RUN \
  ./bin/elasticsearch-plugin install https://artifacts.elastic.co/downloads/elasticsearch-plugins/analysis-icu/analysis-icu-${ELASTIC_VERSION}.zip && \
  ./bin/elasticsearch-plugin install https://github.com/vhyza/elasticsearch-analysis-lemmagen/releases/download/v${ELASTIC_VERSION}/elasticsearch-analysis-lemmagen-${ELASTIC_VERSION}-plugin.zip && \
  cd config && \
  curl -L -O https://github.com/vhyza/lemmagen-lexicons/raw/refs/heads/master/free/lexicons/sl.lem

# TODO: Remove this once Elasticsearch is upgraded to a version which bundles a JDK with the fix for CVE-2026-114938 (Java4Shell).
#       The JDK bundled with Elasticsearch 7.17.9 is Java 19, which receives no fixes. Its Base64 decoder is vulnerable on CPUs with AVX-512 VBMI.
#       Disabling Base64 intrinsics makes the JVM use the plain Java decoder instead.
RUN echo "-XX:-UseBASE64Intrinsics" > config/jvm.options.d/java4shell.options

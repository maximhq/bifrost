# Heroku builds Docker images with the build context fixed to the directory
# that holds the Dockerfile, so the repository Dockerfile (which needs the
# whole tree) cannot be used there. This one-liner makes the Heroku "build" a
# pull of the published image instead. The tag and the digest of its
# multi-arch index are pinned and bumped together by the release pipeline
# (.github/workflows/scripts/bump-deploy-image-tags.sh), so a moved tag on
# Docker Hub cannot change what Heroku builds.
FROM maximhq/bifrost:v2.5.0@sha256:b5258c5f11c79064fc8280e49513f54c0b1da81c78bd11d3b4c1f62f8926d1ab

#!/bin/sh
# Select the CSI component to run from the combined csi-driver image.
#
#   entrypoint-csi.sh                  # kouja-csi-controller
#   entrypoint-csi.sh controller ...   # kouja-csi-controller
#   entrypoint-csi.sh node ...         # kouja-csi-node via entrypoint-node.sh
#   entrypoint-csi.sh --flag ...       # kouja-csi-controller (pod args)
#   entrypoint-csi.sh <command> ...    # run <command> directly
set -eu

if [ "$#" -eq 0 ]; then
  exec /usr/local/bin/kouja-csi-controller
fi

case "$1" in
  controller)
    shift
    exec /usr/local/bin/kouja-csi-controller "$@"
    ;;
  node)
    shift
    exec /usr/local/bin/entrypoint-node.sh "$@"
    ;;
  -*)
    exec /usr/local/bin/kouja-csi-controller "$@"
    ;;
  *)
    exec "$@"
    ;;
esac

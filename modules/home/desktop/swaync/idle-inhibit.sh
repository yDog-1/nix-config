case "${1:-}" in
  state)
    if dms ipc call inhibit status | grep -q 'Idle inhibit is enabled'; then
      echo TRUE
    else
      echo FALSE
    fi
    ;;
  toggle)
    case "${SWAYNC_TOGGLE_STATE:-}" in
      true) dms ipc call inhibit enable ;;
      *) dms ipc call inhibit disable ;;
    esac
    ;;
  *)
    echo "usage: $0 {state|toggle}" >&2
    exit 2
    ;;
esac

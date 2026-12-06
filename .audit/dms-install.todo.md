# DMS installation

- [x] Trace the affected subsystem.
- [x] Architect the configuration shape.
- Blocking first steps. Inspect current DMS input and affected config before editing.
- Independent workstreams. n/a: DMS, SwayNC, and Waybar edits share one Home Manager module graph and should be implemented as one coherent configuration.
- Shared mutable state. n/a: one owner edits the target checkout; no parallel file writers.
- Smallest safe decomposition. One owner is best because service ownership, Waybar widget configuration, and DMS startup are coupled in the same desktop graph.
- [x] Implement DMS, disable SwayNC, and remove/adapt its Waybar widget.
- [x] Inspect actual conflict risks and address relevant ones. DMS takes org.freedesktop.Notifications; SwayNC is no longer WantedBy the graphical session. Waybar remains explicitly launched by Hyprland, so the known duplicate-bar possibility is accepted as requested.
- [x] Verify the Home Manager configuration and affected behavior.
- Rebase into small, ordered commits. skip: user explicitly requested no commit.
- If the design is contested, interrogate before shipping. skip: no contested design expected; user chose to accept bar duplication and loss of SwayNC panel.
- Run Opening a PR. skip: user requested no commit and did not ask for a PR.

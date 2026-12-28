{
  inputs,
  pkgs,
  ...
}: let
  inherit (import ../../../lib/style/catppuccin-colors.nix) colors accent;
  tmux-open-nvim =
    pkgs.runCommand "tmux-open-nvim" {
      src = inputs.tmux-open-nvim;
      nativeBuildInputs = [pkgs.makeWrapper];
    } ''
      install -Dm755 "$src/scripts/ton" "$out/libexec/ton"
      # Select the strategy per invocation without changing tmux's global options.
      substituteInPlace "$out/libexec/ton" \
        --replace-fail 'OPEN_STRATEGY="$(get_tmux_option "ton-open-strategy" ":e")"' \
          'OPEN_STRATEGY="''${TON_OPEN_STRATEGY:-$(get_tmux_option "ton-open-strategy" ":e")}"'
      patchShebangs "$out/libexec/ton"

      for command in ton tont; do
        strategy=":e"
        if [[ "$command" == tont ]]; then
          strategy=":tabnew"
        fi
        makeWrapper "$out/libexec/ton" "$out/bin/$command" \
          --set TON_OPEN_STRATEGY "$strategy" \
          --prefix PATH : ${pkgs.lib.makeBinPath [pkgs.coreutils pkgs.gawk pkgs.procps pkgs.tmux]} \
          --suffix PATH : ${pkgs.lib.makeBinPath [pkgs.neovim]}
      done
    '';
  seshCompletion = pkgs.runCommand "sesh-completion" {} ''
    mkdir -p $out/share/zsh/site-functions
    ${pkgs.sesh}/bin/sesh completion zsh > $out/share/zsh/site-functions/_sesh
  '';
  tmux-sesh = pkgs.writeShellScriptBin "tmux-sesh" ''
    session="$(${pkgs.sesh}/bin/sesh list --hide-duplicates | ${pkgs.fzf}/bin/fzf \
      --height=100% \
      --no-sort \
      --layout=reverse \
      --border-label=' sesh ' \
      --prompt='session> ' \
      --preview='${pkgs.sesh}/bin/sesh preview {}' \
      --preview-window='right:55%')"

    if [[ -n "$session" ]]; then
      exec ${pkgs.sesh}/bin/sesh connect "$session"
    fi
  '';
in {
  home.packages = [
    pkgs.sesh
    seshCompletion
    tmux-open-nvim
  ];

  programs.tmux = {
    enable = true;

    plugins = [
      {
        plugin = pkgs.tmuxPlugins.fingers;
        extraConfig = ''
          set -g @fingers-key "f"
          set -g @fingers-jump-key "g"
        '';
      }
      {
        plugin = pkgs.tmuxPlugins.catppuccin;
        extraConfig = ''
          set -g @catppuccin_flavor "mocha"
          set -g @catppuccin_window_status_style "basic"
          set -g @catppuccin_window_number_color "#{@thm_surface_0}"
          set -g @catppuccin_window_text_color "#{@thm_surface_0}"
          set -g @catppuccin_window_current_number_color "#{@thm_mauve}"
          set -g @catppuccin_window_text "#[fg=#{@thm_overlay_1}] #W"
          set -g @catppuccin_window_current_text " #W"
          set -g @catppuccin_directory_icon " "
          set -g @catppuccin_date_time_icon " "
          set -g @catppuccin_status_directory_text_fg "#{@thm_crust}"
          set -g @catppuccin_status_directory_text_bg "#{@thm_rosewater}"
          set -g @catppuccin_status_date_time_text_fg "#{@thm_crust}"
          set -g @catppuccin_status_date_time_text_bg "#{@thm_sapphire}"
          set -g @catppuccin_status_background "default"
          set -g @catppuccin_status_left_separator "█"
          set -g @catppuccin_status_right_separator "█"
        '';
      }
      pkgs.tmuxPlugins.resurrect
      {
        plugin = pkgs.tmuxPlugins.continuum;
        extraConfig = ''
          set -g @continuum-restore "off"
          set -g @continuum-save-interval "15"

          # Define status-right before continuum appends its autosave hook.
          # programs.tmux.extraConfig is emitted after plugins and would overwrite it.
          set -g status-left ""
          set -g status-style "fg=#{@thm_text},bg=#{@thm_base}"
          set -g status-right-length 100
          set -g window-status-separator ""
          set -g status-right "#{E:@catppuccin_status_directory}"
          set -agF status-right "#{E:@catppuccin_status_date_time}"
        '';
      }
    ];

    baseIndex = 1;
    clock24 = true;
    customPaneNavigationAndResize = false;
    escapeTime = 10;
    focusEvents = true;
    historyLimit = 100000;
    keyMode = "vi";
    mouse = true;
    prefix = "C-b";
    terminal = "tmux-256color";

    extraConfig = ''
      set -g @ton-prioritize-window true
      set -g @ton-menu-style "fg=${colors.text},bg=${colors.base}"
      set -g @ton-menu-selected-style "fg=${colors.base},bg=${colors.${accent}}"

      set -g allow-passthrough on
      set -g visual-activity off
      set -s copy-command '${pkgs.wl-clipboard}/bin/wl-copy'
      bind -T copy-mode-vi y send-keys -X copy-pipe-and-cancel

      set -s extended-keys on
      set -s extended-keys-format csi-u
      set -as terminal-features ',xterm*:extkeys'

      set -g pane-base-index 1
      set -g renumber-windows on

      bind F command-prompt { find-window -Z "%%" }

      bind n split-window -v -c "#{pane_current_path}"
      bind s split-window -v -c "#{pane_current_path}"
      bind S split-window -v -c "#{pane_current_path}"
      bind v split-window -h -c "#{pane_current_path}"

      bind h select-pane -L
      bind j select-pane -D
      bind k select-pane -U
      bind l select-pane -R
      bind C-h select-pane -L
      bind C-j select-pane -D
      bind C-k select-pane -U
      bind C-l select-pane -R

      bind H swap-pane -t '{left-of}'
      bind J swap-pane -t '{down-of}'
      bind K swap-pane -t '{up-of}'
      bind L swap-pane -t '{right-of}'

      bind c kill-pane
      bind q kill-pane
      bind o display-popup -E -w 80% -h 70% -d "#{pane_current_path}" "${tmux-sesh}/bin/tmux-sesh"
      bind -n M-g display-popup -E -w 80% -h 70% -d "#{pane_current_path}" "${pkgs.lazygit}/bin/lazygit"

      bind C-w select-pane -t :.+
      bind w select-pane -t :.+
      bind W select-pane -t :.-
      bind p last-pane

      bind = select-layout even-horizontal
      bind + resize-pane -D 5
      bind - resize-pane -U 5
      bind < resize-pane -L 5
      bind > resize-pane -R 5

      bind _ resize-pane -Z
      bind | resize-pane -Z
      bind r rotate-window
      bind R rotate-window -D
      bind x swap-pane -D
      bind T break-pane

      bind -T copy-mode-vi v send -X begin-selection
      bind -T copy-mode-vi C-v send -X rectangle-toggle

    '';
  };
}

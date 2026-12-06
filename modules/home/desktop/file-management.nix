{
  lib,
  pkgs,
  ...
}: {
  home.packages = with pkgs; [
    xarchiver
    ffmpegthumbnailer
  ];

  xdg = {
    mimeApps = {
      enable = true;
      defaultApplications =
        {
          "inode/directory" = "dev.duxlabs.files.desktop";
        }
        // lib.genAttrs [
          "application/gzip"
          "application/vnd.ms-cab-compressed"
          "application/vnd.rar"
          "application/x-7z-compressed"
          "application/x-archive"
          "application/x-arj"
          "application/x-bzip"
          "application/x-bzip-compressed-tar"
          "application/x-bzip1"
          "application/x-bzip1-compressed-tar"
          "application/x-bzip3"
          "application/x-bzip3-compressed-tar"
          "application/x-compress"
          "application/x-compressed-tar"
          "application/x-cpio"
          "application/x-lha"
          "application/x-lrzip"
          "application/x-lrzip-compressed-tar"
          "application/x-lz4"
          "application/x-lz4-compressed-tar"
          "application/x-lzip"
          "application/x-lzip-compressed-tar"
          "application/x-lzma"
          "application/x-lzma-compressed-tar"
          "application/x-lzop"
          "application/x-rar"
          "application/x-rzip"
          "application/x-rzip-compressed-tar"
          "application/x-tar"
          "application/x-tarz"
          "application/x-tzo"
          "application/x-xz"
          "application/x-xz-compressed-tar"
          "application/x-zstd-compressed-tar"
          "application/zip"
          "application/zstd"
        ] (_: "xarchiver.desktop");
    };
  };
}

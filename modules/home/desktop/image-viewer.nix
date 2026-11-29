{pkgs, ...}: {
  home.packages = with pkgs; [
    nomacs
  ];

  xdg.mimeApps = {
    enable = true;
    defaultApplications = {
      "image/avif" = "org.nomacs.ImageLounge.desktop";
      "image/bmp" = "org.nomacs.ImageLounge.desktop";
      "image/gif" = "org.nomacs.ImageLounge.desktop";
      "image/jpeg" = "org.nomacs.ImageLounge.desktop";
      "image/png" = "org.nomacs.ImageLounge.desktop";
      "image/svg+xml" = "org.nomacs.ImageLounge.desktop";
      "image/svg+xml-compressed" = "org.nomacs.ImageLounge.desktop";
      "image/tiff" = "org.nomacs.ImageLounge.desktop";
      "image/webp" = "org.nomacs.ImageLounge.desktop";
    };
  };
}

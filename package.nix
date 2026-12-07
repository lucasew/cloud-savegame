{ lib, buildGoModule }:

buildGoModule {
  pname = "cloud-savegame";
  version = builtins.replaceStrings ["\n"] [""] (builtins.readFile ./VERSION);

  src = ./.;

  vendorHash = "sha256-cDEJnnUvVBNhNP7YoaWchF9n2rEU9Kbl6ctIzd/WvWs=";

  subPackages = [ "cmd/cloud-savegame" ];

  postInstall = ''
    mv $out/bin/cloud-savegame $out/bin/cloud_savegame
  '';

  meta = with lib; {
    description = "Cloud Savegame Backup Tool";
    mainProgram = "cloud_savegame";
    license = licenses.mit;
  };
}

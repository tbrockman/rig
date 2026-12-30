# A guest for a Mac: rig's base on a disk Virtualization.framework boots,
# in place of nixpkgs' Incus VM module. mkGuest builds one beside each Incus
# guest (nixosConfigurations.<attr>.vz.aarch64-linux), and `rig image build`
# on a Mac builds its system.build.vzImage.
#
# systemd-repart lays the disk out without a VM: nixpkgs' usual image builder
# boots one under QEMU, and a Linux builder on a Mac has no /dev/kvm to make
# that bearable. The disk is an EFI system partition holding one UKI and a
# root partition, which the first boot grows to the VM's disk.
{ config, lib, pkgs, modulesPath, ... }:

let
  registration = pkgs.closureInfo { rootPaths = [ config.system.build.toplevel ]; };
in
{
  imports = [
    "${modulesPath}/image/repart.nix"
    "${modulesPath}/profiles/qemu-guest.nix"
  ];

  # rig-guestd does what the Incus agent does on Linux hosts.
  virtualisation.incus.agent.enable = lib.mkForce false;

  boot.loader.grub.enable = false;
  boot.initrd.systemd.enable = true;
  boot.initrd.availableKernelModules = [ "virtio_pci" "virtio_blk" "virtio_console" "virtio_net" "virtiofs" ];
  boot.kernelModules = [ "vmw_vsock_virtio_transport" ];
  # The framework does not report a guest's panic, and goes on calling the
  # VM running; panic=5 makes the guest stop itself, which it does report.
  boot.kernelParams = [ "console=hvc0" "panic=5" ];

  # The VM's disk is the image's, enlarged: the first boot grows the root
  # partition to fill it, and the filesystem to fill the partition.
  boot.initrd.systemd.repart.enable = true;
  systemd.repart.partitions.root = { Type = "root"; };
  fileSystems."/" = {
    device = "/dev/disk/by-partlabel/nixos";
    fsType = "ext4";
    autoResize = true;
  };

  networking.useDHCP = lib.mkDefault true;

  # The image's store is registered in the Nix database at the first boot,
  # so nix in the guest treats it as valid.
  systemd.services.rig-register-store = {
    description = "Register the image's Nix store";
    wantedBy = [ "sysinit.target" ];
    before = [ "sysinit.target" "shutdown.target" "nix-daemon.socket" "nix-daemon.service" ];
    after = [ "local-fs.target" ];
    conflicts = [ "shutdown.target" ];
    unitConfig = {
      DefaultDependencies = false;
      ConditionPathExists = "/nix-path-registration";
    };
    serviceConfig.Type = "oneshot";
    script = ''
      ${config.nix.package.out}/bin/nix-store --load-db < /nix-path-registration
      rm /nix-path-registration
      ${config.nix.package.out}/bin/nix-env -p /nix/var/nix/profiles/system --set /run/current-system
    '';
  };

  # rig-guestd comes from the holder's read-only share at every start, so a
  # guest always runs the agent of the rig that started it, and the image
  # never needs rebuilding for a new one.
  fileSystems."/run/rig-share" = {
    device = "rig";
    fsType = "virtiofs";
    options = [ "ro" "nofail" ];
  };
  systemd.services.rig-guestd = {
    description = "rig's agent: commands, files and probes from the host, over vsock";
    wantedBy = [ "multi-user.target" ];
    after = [ "local-fs.target" ];
    path = with pkgs; [ util-linux e2fsprogs coreutils ];
    unitConfig.RequiresMountsFor = "/run/rig-share";
    serviceConfig = {
      ExecStart = "/run/rig-share/rig-guestd";
      Restart = "always";
      RestartSec = 1;
    };
  };

  image.repart = {
    name = "rig-vz";
    partitions = {
      esp = {
        contents."/EFI/BOOT/BOOTAA64.EFI".source =
          "${config.system.build.uki}/${config.system.boot.loader.ukiFile}";
        repartConfig = {
          Type = "esp";
          Format = "vfat";
          Label = "esp";
          SizeMinBytes = "256M";
        };
      };
      root = {
        storePaths = [ config.system.build.toplevel ];
        contents."/nix-path-registration".source = "${registration}/registration";
        repartConfig = {
          Type = "root";
          Format = "ext4";
          Label = "nixos";
          Minimize = "guess";
        };
      };
    };
  };

  system.build.vzImage = config.system.build.image;
}

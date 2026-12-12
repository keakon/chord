export type InstallPlatform = 'macos' | 'linux' | 'windows';

export function detectInstallPlatform(
  userAgent: string,
  maxTouchPoints: number,
): InstallPlatform | undefined {
  const fingerprint = userAgent.toLowerCase();

  if (
    /android|iphone|ipad|ipod/.test(fingerprint)
    || (/macintosh|macintel/.test(fingerprint) && maxTouchPoints > 1)
  ) {
    return undefined;
  }
  if (/macintosh|mac os x|macintel|macppc|mac68k/.test(fingerprint)) return 'macos';
  if (/\blinux\b|x11/.test(fingerprint)) return 'linux';
  if (/windows|win32|win64/.test(fingerprint)) return 'windows';
  return undefined;
}

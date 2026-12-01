// outboard-display: a headless virtual display for a lid-closed or monitor-less Mac.
//
// GUI jobs (Safari, desktop apps, screenshots) need a display that WindowServer
// renders to. Instead of a dummy HDMI plug, this creates one with the private
// CGVirtualDisplay API (the same one DeskPad and BetterDisplay use). With the lid
// closed, macOS treats it as an external display (clamshell mode): the built-in
// panel stays dark while the virtual one renders.
//
// While the lid is closed it also holds a display-sleep assertion and wakes the
// virtual display if something put it to sleep, so captures never come back
// black and the session never reaches its idle screen lock. With the lid open,
// it holds nothing: the built-in panel sleeps as usual.
//
// Built by `outboard setup` with the Xcode toolchain; run as a service of the
// outboard agent (assets/agent.m). Usage: outboard-display [WIDTH HEIGHT]
#import <Foundation/Foundation.h>
#import <CoreGraphics/CoreGraphics.h>
#import <IOKit/IOKitLib.h>
#import <IOKit/pwr_mgt/IOPMLib.h>
#import <spawn.h>
#import <sys/wait.h>

@interface CGVirtualDisplayDescriptor : NSObject
@property (retain, nonatomic) dispatch_queue_t queue;
@property (retain, nonatomic) NSString *name;
@property (nonatomic) unsigned int maxPixelsHigh;
@property (nonatomic) unsigned int maxPixelsWide;
@property (nonatomic) CGSize sizeInMillimeters;
@property (nonatomic) unsigned int serialNum;
@property (nonatomic) unsigned int productID;
@property (nonatomic) unsigned int vendorID;
@property (copy, nonatomic) void (^terminationHandler)(id, id);
@end
@interface CGVirtualDisplayMode : NSObject
- (instancetype)initWithWidth:(NSUInteger)width height:(NSUInteger)height refreshRate:(double)refreshRate;
@end
@interface CGVirtualDisplaySettings : NSObject
@property (retain, nonatomic) NSArray *modes;
@property (nonatomic) unsigned int hiDPI;
@end
@interface CGVirtualDisplay : NSObject
@property (readonly, nonatomic) CGDirectDisplayID displayID;
- (instancetype)initWithDescriptor:(CGVirtualDisplayDescriptor *)descriptor;
- (BOOL)applySettings:(CGVirtualDisplaySettings *)settings;
@end

static void logf_(NSString *fmt, ...) {
  va_list ap;
  va_start(ap, fmt);
  NSString *s = [[NSString alloc] initWithFormat:fmt arguments:ap];
  va_end(ap);
  NSString *ts = [NSISO8601DateFormatter stringFromDate:[NSDate date] timeZone:[NSTimeZone timeZoneWithAbbreviation:@"UTC"]
                                          formatOptions:NSISO8601DateFormatWithInternetDateTime];
  printf("%s %s\n", ts.UTF8String, s.UTF8String);
  fflush(stdout);
}

// builtinAwake reports the built-in panel still online and awake. With the lid
// closed, that happens when the lid was already shut at boot: macOS only
// switches to clamshell mode (built-in off, virtual display main) on a lid or
// display sleep/wake event, and the panel may stay lit behind the lid.
static BOOL builtinAwake(void) {
  CGDirectDisplayID ids[16];
  uint32_t n = 0;
  if (CGGetOnlineDisplayList(16, ids, &n) != kCGErrorSuccess) return NO;
  for (uint32_t i = 0; i < n; i++)
    if (CGDisplayIsBuiltin(ids[i]) && !CGDisplayIsAsleep(ids[i])) return YES;
  return NO;
}

// sleepDisplays runs `pmset displaysleepnow`; the next tick wakes the virtual
// display, and that sleep/wake cycle puts macOS into clamshell mode.
static void sleepDisplays(void) {
  extern char **environ;
  pid_t pid;
  char *argv[] = {"/usr/bin/pmset", "displaysleepnow", NULL};
  if (posix_spawn(&pid, argv[0], NULL, NULL, argv, environ) == 0) waitpid(pid, NULL, 0);
}

// claimMain makes our display the main one when the main display is a stale
// copy of it: after a helper restart, WindowServer keeps the old virtual
// display for about two minutes, and it may stay main while rendering
// nothing (captures come back black).
static void claimMain(CGDirectDisplayID did) {
  CGDirectDisplayID main = CGMainDisplayID();
  if (main == did || CGDisplayVendorNumber(main) != 0x0b0a) return;
  CGDisplayConfigRef cfg;
  if (CGBeginDisplayConfiguration(&cfg) != kCGErrorSuccess) return;
  CGConfigureDisplayOrigin(cfg, did, 0, 0);
  CGConfigureDisplayOrigin(cfg, main, (int32_t)CGDisplayPixelsWide(did), 0);
  if (CGCompleteDisplayConfiguration(cfg, kCGConfigureForSession) == kCGErrorSuccess)
    logf_(@"a stale virtual display (%u) was main: made display %u main", main, did);
  else
    CGCancelDisplayConfiguration(cfg);
}

static BOOL lidClosed(void) {
  io_service_t root = IOServiceGetMatchingService(kIOMainPortDefault, IOServiceMatching("IOPMrootDomain"));
  if (!root) return NO;
  CFTypeRef v = IORegistryEntryCreateCFProperty(root, CFSTR("AppleClamshellState"), kCFAllocatorDefault, 0);
  IOObjectRelease(root);
  BOOL closed = v && CFGetTypeID(v) == CFBooleanGetTypeID() && CFBooleanGetValue((CFBooleanRef)v);
  if (v) CFRelease(v);
  return closed;
}

int main(int argc, char **argv) {
  @autoreleasepool {
    unsigned w = 1920, h = 1080;
    if (argc == 3) { w = (unsigned)atoi(argv[1]); h = (unsigned)atoi(argv[2]); }
    if (w < 640 || h < 480 || w > 7680 || h > 4320) { fprintf(stderr, "usage: outboard-display [WIDTH HEIGHT]\n"); return 2; }

    // WindowServer keeps a removed display around for a while, and a new one
    // with the same identity fails until it is gone. Try a few identities
    // (bounded, so display preferences don't pile up), then wait and retry.
    __block CGVirtualDisplay *vd = nil;
    for (int attempt = 0; !vd && attempt < 24; attempt++) {
      if (attempt > 0 && attempt % 4 == 0) sleep(5);
      CGVirtualDisplayDescriptor *d = [CGVirtualDisplayDescriptor new];
      d.queue = dispatch_get_main_queue();
      d.name = @"outboard virtual display";
      d.maxPixelsWide = w;
      d.maxPixelsHigh = h;
      d.sizeInMillimeters = CGSizeMake(25.4 * w / 96.0, 25.4 * h / 96.0);
      d.serialNum = 0x0b0a + attempt % 4; d.productID = 0x0b0a; d.vendorID = 0x0b0a;
      d.terminationHandler = ^(id a, id b) { logf_(@"virtual display terminated by the system"); exit(1); };
      vd = [[CGVirtualDisplay alloc] initWithDescriptor:d];
    }
    if (!vd) { logf_(@"CGVirtualDisplay unavailable (not in a GUI session, or the private API changed)"); return 1; }
    CGVirtualDisplaySettings *s = [CGVirtualDisplaySettings new];
    s.hiDPI = 0;
    s.modes = @[[[CGVirtualDisplayMode alloc] initWithWidth:w height:h refreshRate:60]];
    if (![vd applySettings:s]) { logf_(@"applying the %ux%u mode failed", w, h); return 1; }
    // Remove the display cleanly on SIGTERM (launchctl stop, setup reinstall).
    signal(SIGTERM, SIG_IGN);
    dispatch_source_t term = dispatch_source_create(DISPATCH_SOURCE_TYPE_SIGNAL, SIGTERM, 0, dispatch_get_main_queue());
    dispatch_source_set_event_handler(term, ^{
      logf_(@"SIGTERM: removing the virtual display");
      vd = nil;
      dispatch_after(dispatch_time(DISPATCH_TIME_NOW, NSEC_PER_SEC / 2), dispatch_get_main_queue(), ^{ exit(0); });
    });
    dispatch_resume(term);
    CGDirectDisplayID did = vd.displayID;
    logf_(@"virtual display %u up at %ux%u", did, w, h);

    __block IOPMAssertionID keepAwake = kIOPMNullAssertionID;
    __block int last = -1;
    __block NSDate *lastCycle = [NSDate distantPast];
    void (^tick)(void) = ^{
      BOOL closed = lidClosed();
      claimMain(did);
      if (closed && builtinAwake() && -[lastCycle timeIntervalSinceNow] > 60) {
        lastCycle = [NSDate date];
        logf_(@"lid closed but the built-in panel is on: cycling display sleep to enter clamshell mode");
        sleepDisplays();
        return; // the next tick wakes the virtual display
      }
      if (closed && keepAwake == kIOPMNullAssertionID) {
        IOPMAssertionCreateWithName(kIOPMAssertionTypePreventUserIdleDisplaySleep, kIOPMAssertionLevelOn,
                                    CFSTR("outboard: lid closed, keep the virtual display rendering"), &keepAwake);
      } else if (!closed && keepAwake != kIOPMNullAssertionID) {
        IOPMAssertionRelease(keepAwake);
        keepAwake = kIOPMNullAssertionID;
      }
      if (closed && CGDisplayIsAsleep(did)) {
        IOPMAssertionID ua = kIOPMNullAssertionID;
        IOPMAssertionDeclareUserActivity(CFSTR("outboard: wake the virtual display"), kIOPMUserActiveLocal, &ua);
        if (ua != kIOPMNullAssertionID) IOPMAssertionRelease(ua);
        logf_(@"lid closed and display asleep: woke it");
      }
      if ((int)closed != last) {
        logf_(closed ? @"lid closed: holding display awake" : @"lid open: display sleeps normally");
        last = closed;
      }
    };
    tick();
    dispatch_source_t t = dispatch_source_create(DISPATCH_SOURCE_TYPE_TIMER, 0, 0, dispatch_get_main_queue());
    dispatch_source_set_timer(t, dispatch_time(DISPATCH_TIME_NOW, 5 * NSEC_PER_SEC), 5 * NSEC_PER_SEC, NSEC_PER_SEC);
    dispatch_source_set_event_handler(t, tick);
    dispatch_resume(t);
    dispatch_main();
  }
}

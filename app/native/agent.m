// Outboard.app/Contents/MacOS/Outboard: the app that holds the Mac's privacy
// permissions for every agent.
//
// macOS gives a permission (Screen Recording, Accessibility, Local Network...)
// to the *responsible* process: the one launchd started, on behalf of all its
// children. This is that process: launchd runs it as outboard's one
// LaunchAgent, and it runs outboard's service (so every job) and the virtual
// display. T3 Code's LaunchAgent runs behind it too (`run`), so T3's agents
// have the same permissions.
//
// The app is signed with a certificate that setup keeps, so the permissions
// survive a rebuild of this file. It is small and generic so that it rarely
// needs one.
//
//   Outboard                  supervise $OUTBOARD_HOME/agent/services.json:
//                             {"services":[{"name","argv":[],"log","env":{}}]}
//                             restart on exit (backoff), SIGHUP reloads (only
//                             changed services restart), SIGTERM stops all.
//   Outboard run CMD ARGS...  run a command with this app's permissions, when
//                             launchd is what started this process
//   Outboard status           print {"screen_recording","accessibility",...}
//   Outboard request          ask macOS for both (adds Outboard to both lists
//                             in System Settings, with its prompts), then status
//   Outboard netstatus GATEWAY  add "local_network": allowed|denied
//                             (a TCP connect to the LAN's router)
//   Outboard request-net GATEWAY  a Bonjour browse first: the first one ever
//                             shows the prompt and lists Outboard
//   Outboard prompts          list permission and password dialogs on screen,
//                             with their text (Accessibility)
//
// Built and signed by `outboard setup`; see internal/setup/app.go.
#import <Foundation/Foundation.h>
#import <CoreGraphics/CoreGraphics.h>
#import <ApplicationServices/ApplicationServices.h>
#import <Network/Network.h>
#import <dns_sd.h>
#import <libproc.h>
#import <arpa/inet.h>
#import <spawn.h>
#import <signal.h>
#import <sys/wait.h>
#import <sys/resource.h>
#import <fcntl.h>

extern char **environ;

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

static void printJSON(id obj) {
  NSData *d = [NSJSONSerialization dataWithJSONObject:obj options:NSJSONWritingSortedKeys error:nil];
  printf("%s\n", [[NSString alloc] initWithData:d encoding:NSUTF8StringEncoding].UTF8String);
  fflush(stdout);
}

// Local Network has no API to read its state (TN3179).
//
// request: a Bonjour browse is the documented trigger. The first one ever
// shows macOS's prompt and lists the app under Privacy & Security → Local
// Network. (The browse itself can't tell "allowed" from "not answered yet".)
static void requestLocalNetwork(double timeout) {
  nw_browse_descriptor_t desc = nw_browse_descriptor_create_bonjour_service("_outboard-probe._tcp", "local.");
  nw_browser_t b = nw_browser_create(desc, nw_parameters_create());
  nw_browser_set_queue(b, dispatch_get_global_queue(QOS_CLASS_USER_INITIATED, 0));
  nw_browser_set_state_changed_handler(b, ^(nw_browser_state_t st, nw_error_t err){});
  nw_browser_start(b);
  [NSThread sleepForTimeInterval:timeout];
  nw_browser_cancel(b);
}

// status: a TCP connect to the LAN's router. Without access (denied, or the
// prompt not answered yet) it fails at once with EHOSTUNREACH; with access it
// connects, is refused, or times out. Measured on macOS 27.2.
static NSString *localNetwork(NSString *gateway) {
  if (!gateway.length) return @"unknown (no default gateway)";
  struct sockaddr_in sa = {.sin_len = sizeof sa, .sin_family = AF_INET, .sin_port = htons(53)};
  if (inet_pton(AF_INET, gateway.UTF8String, &sa.sin_addr) != 1) return @"unknown (not an IPv4 gateway)";
  int fd = socket(AF_INET, SOCK_STREAM, 0);
  if (fd < 0) return @"unknown (socket)";
  fcntl(fd, F_SETFL, O_NONBLOCK);
  int rc = connect(fd, (struct sockaddr *)&sa, sizeof sa), e = rc == 0 ? 0 : errno;
  if (e == EINPROGRESS) {
    fd_set w;
    FD_ZERO(&w);
    FD_SET(fd, &w);
    struct timeval tv = {.tv_sec = 1, .tv_usec = 500000};
    if (select(fd + 1, NULL, &w, NULL, &tv) == 1) {
      socklen_t l = sizeof e;
      getsockopt(fd, SOL_SOCKET, SO_ERROR, &e, &l);
    } else {
      e = ETIMEDOUT;  // something answered slowly or not at all: the LAN was reached
    }
  }
  close(fd);
  return (e == EHOSTUNREACH || e == EPERM) ? @"denied" : @"allowed";
}

// Only a process with Full Disk Access can open the system's own TCC database;
// without it the open fails silently, with no prompt.
static BOOL fullDiskAccess(void) {
  int fd = open("/Library/Application Support/com.apple.TCC/TCC.db", O_RDONLY);
  if (fd >= 0) close(fd);
  return fd >= 0;
}

static NSMutableDictionary *status(void) {
  return [@{
    @"bundle" : NSBundle.mainBundle.bundleIdentifier ?: @"",
    @"executable" : NSBundle.mainBundle.executablePath ?: @"",
    @"pid" : @(getpid()),
    @"screen_recording" : CGPreflightScreenCaptureAccess() ? @YES : @NO,
    @"accessibility" : AXIsProcessTrusted() ? @YES : @NO,
    @"full_disk_access" : fullDiskAccess() ? @YES : @NO,
  } mutableCopy];
}

static int printStatus(void) {
  printJSON(status());
  return 0;
}

// ---- dialogs on screen ----
//
// Permission prompts ("“X” would like to access…"), password dialogs and
// Gatekeeper alerts refuse synthetic clicks, from automation and from remote
// screen sharing alike, so nothing can answer them but a person at the Mac.
// Left alone they pile up on the screen. This lists them, so `outboard
// status` can say what each is and which System Settings switch settles it.

// Processes that draw such dialogs. A system process's window at the modal
// panel level counts too, for the ones not listed here.
static NSSet *promptOwners(void) {
  return [NSSet setWithArray:@[
    @"UserNotificationCenter", @"universalAccessAuthWarn", @"SecurityAgent", @"CoreServicesUIAgent", @"coreautha",
    @"tccd", @"Install Command Line Developer Tools", @"AuthenticationServicesAgent", @"ScopedBookmarkAgent"
  ]];
}

static NSString *axString(AXUIElementRef el, CFStringRef attr) {
  CFTypeRef v = NULL;
  if (AXUIElementCopyAttributeValue(el, attr, &v) != kAXErrorSuccess || !v) return nil;
  id o = CFBridgingRelease(v);
  return [o isKindOfClass:NSString.class] && [o length] ? o : nil;
}

static void collect(AXUIElementRef el, NSMutableArray *texts, NSMutableArray *buttons, int depth) {
  if (depth > 10) return;
  NSString *role = axString(el, kAXRoleAttribute);
  if ([role isEqual:@"AXStaticText"] || [role isEqual:@"AXTextArea"]) {
    NSString *v = axString(el, kAXValueAttribute) ?: axString(el, kAXTitleAttribute);
    if (v) [texts addObject:v];
  } else if ([role isEqual:@"AXButton"]) {
    NSString *t = axString(el, kAXTitleAttribute) ?: axString(el, kAXDescriptionAttribute);
    if (t) [buttons addObject:t];
  } else if ([role isEqual:@"AXTextField"] && ![axString(el, kAXSubroleAttribute) isEqual:@"AXSecureTextField"]) {
    NSString *t = axString(el, kAXPlaceholderValueAttribute) ?: axString(el, kAXDescriptionAttribute);
    if (t) [texts addObject:[NSString stringWithFormat:@"[field: %@]", t]];
  }
  CFTypeRef kids = NULL;
  if (AXUIElementCopyAttributeValue(el, kAXChildrenAttribute, &kids) == kAXErrorSuccess && kids) {
    for (id k in (__bridge NSArray *)kids) collect((__bridge AXUIElementRef)k, texts, buttons, depth + 1);
    CFRelease(kids);
  }
}

// The AX window of pid that matches the CG window (else the only one).
static AXUIElementRef axWindow(pid_t pid, NSDictionary *bounds) {
  AXUIElementRef app = AXUIElementCreateApplication(pid);
  AXUIElementSetMessagingTimeout(app, 2.0);
  CFTypeRef wins = NULL;
  AXUIElementRef found = NULL;
  if (AXUIElementCopyAttributeValue(app, kAXWindowsAttribute, &wins) == kAXErrorSuccess && wins) {
    NSArray *ws = (__bridge NSArray *)wins;
    for (id w in ws) {
      CFTypeRef pv = NULL, sv = NULL;
      CGPoint p = {0};
      CGSize sz = {0};
      if (AXUIElementCopyAttributeValue((__bridge AXUIElementRef)w, kAXPositionAttribute, &pv) == kAXErrorSuccess && pv) {
        AXValueGetValue(pv, kAXValueCGPointType, &p);
        CFRelease(pv);
      }
      if (AXUIElementCopyAttributeValue((__bridge AXUIElementRef)w, kAXSizeAttribute, &sv) == kAXErrorSuccess && sv) {
        AXValueGetValue(sv, kAXValueCGSizeType, &sz);
        CFRelease(sv);
      }
      // CG bounds include the shadow; the AX frame doesn't. Compare centres.
      double cx = [bounds[@"X"] doubleValue] + [bounds[@"Width"] doubleValue] / 2, cy = [bounds[@"Y"] doubleValue] + [bounds[@"Height"] doubleValue] / 2;
      if (fabs(p.x + sz.width / 2 - cx) < 3 && fabs(p.y + sz.height / 2 - cy) < 3 && sz.width <= [bounds[@"Width"] doubleValue] + 2) {
        found = (__bridge AXUIElementRef)w;
        break;
      }
    }
    if (!found && ws.count == 1) found = (__bridge AXUIElementRef)ws[0];
    if (found) CFRetain(found);
    CFRelease(wins);
  }
  CFRelease(app);
  return found;
}

static int printPrompts(void) {
  NSArray *all = CFBridgingRelease(CGWindowListCopyWindowInfo(kCGWindowListOptionOnScreenOnly | kCGWindowListExcludeDesktopElements, kCGNullWindowID));
  NSMutableArray *out = [NSMutableArray array];
  for (NSDictionary *w in all) {
    NSString *owner = w[(id)kCGWindowOwnerName] ?: @"";
    pid_t pid = [w[(id)kCGWindowOwnerPID] intValue];
    long layer = [w[(id)kCGWindowLayer] longValue];
    NSDictionary *b = w[(id)kCGWindowBounds];
    if ([b[@"Height"] doubleValue] < 40) continue;
    char path[PROC_PIDPATHINFO_MAXSIZE] = {0};
    proc_pidpath(pid, path, sizeof path);
    NSString *exe = @(path);
    BOOL listed = [promptOwners() containsObject:owner];
    BOOL systemModal = layer == kCGModalPanelWindowLevel && [exe hasPrefix:@"/System/"];
    if (!listed && !systemModal) continue;
    NSMutableArray *texts = [NSMutableArray array], *buttons = [NSMutableArray array];
    AXUIElementRef ax = axWindow(pid, b);
    if (ax) {
      collect(ax, texts, buttons, 0);
      CFRelease(ax);
    }
    [out addObject:@{
      @"owner" : owner,
      @"pid" : @(pid),
      @"executable" : exe,
      @"window" : w[(id)kCGWindowNumber] ?: @0,
      @"layer" : @(layer),
      @"bounds" : @[ b[@"X"] ?: @0, b[@"Y"] ?: @0, b[@"Width"] ?: @0, b[@"Height"] ?: @0 ],
      @"texts" : texts,
      @"buttons" : buttons,
    }];
  }
  printJSON(@{@"prompts" : out, @"screen_recording" : CGPreflightScreenCaptureAccess() ? @YES : @NO, @"accessibility" : AXIsProcessTrusted() ? @YES : @NO});
  return 0;
}

// ---- supervisor ----

@interface Service : NSObject
@property NSString *name;
@property NSDictionary *spec;  // as read from services.json
@property NSDictionary *next;  // replacement spec to start once this one exits
@property pid_t pid;
@property BOOL wanted;
@property NSDate *started;
@property int failures;
@end
@implementation Service
@end

static NSString *dir;
static NSMutableDictionary<NSString *, Service *> *services;
static BOOL stopping;

static NSDictionary *readSpecs(void) {
  NSData *d = [NSData dataWithContentsOfFile:[dir stringByAppendingPathComponent:@"services.json"]];
  NSDictionary *j = d ? [NSJSONSerialization JSONObjectWithData:d options:0 error:nil] : nil;
  NSMutableDictionary *out = [NSMutableDictionary dictionary];
  for (NSDictionary *s in ([j isKindOfClass:NSDictionary.class] ? j[@"services"] : nil)) {
    if ([s isKindOfClass:NSDictionary.class] && [s[@"name"] isKindOfClass:NSString.class] && [s[@"argv"] count] > 0) out[s[@"name"]] = s;
  }
  if (!j) logf_(@"no readable %@/services.json; nothing to run", dir);
  return out;
}

static void start(Service *s) {
  NSArray *argv = s.spec[@"argv"];
  NSString *log = s.spec[@"log"] ?: @"/dev/null";
  [NSFileManager.defaultManager createDirectoryAtPath:log.stringByDeletingLastPathComponent withIntermediateDirectories:YES attributes:nil error:nil];
  posix_spawn_file_actions_t fa;
  posix_spawn_file_actions_init(&fa);
  posix_spawn_file_actions_addopen(&fa, 0, "/dev/null", O_RDONLY, 0);
  posix_spawn_file_actions_addopen(&fa, 1, log.fileSystemRepresentation, O_WRONLY | O_CREAT | O_APPEND, 0644);
  posix_spawn_file_actions_adddup2(&fa, 1, 2);
  posix_spawnattr_t at;
  posix_spawnattr_init(&at);
  // Own process group (signals to the agent don't hit services directly);
  // default signal handling, and no fds of ours leak into children.
  sigset_t none, all;
  sigemptyset(&none);
  sigfillset(&all);
  posix_spawnattr_setsigmask(&at, &none);
  posix_spawnattr_setsigdefault(&at, &all);
  posix_spawnattr_setpgroup(&at, 0);
  posix_spawnattr_setflags(&at, POSIX_SPAWN_SETPGROUP | POSIX_SPAWN_SETSIGMASK | POSIX_SPAWN_SETSIGDEF | POSIX_SPAWN_CLOEXEC_DEFAULT);

  NSMutableDictionary *env = [NSProcessInfo.processInfo.environment mutableCopy];
  [env addEntriesFromDictionary:s.spec[@"env"] ?: @{}];
  char **cenv = calloc(env.count + 1, sizeof(char *));
  int i = 0;
  for (NSString *k in env) cenv[i++] = strdup([NSString stringWithFormat:@"%@=%@", k, env[k]].UTF8String);
  char **cargv = calloc(argv.count + 1, sizeof(char *));
  for (NSUInteger j = 0; j < argv.count; j++) cargv[j] = strdup([argv[j] UTF8String]);

  pid_t pid = 0;
  int err = posix_spawn(&pid, cargv[0], &fa, &at, cargv, cenv);
  for (char **p = cenv; *p; p++) free(*p);
  for (char **p = cargv; *p; p++) free(*p);
  free(cenv);
  free(cargv);
  posix_spawn_file_actions_destroy(&fa);
  posix_spawnattr_destroy(&at);

  s.started = [NSDate date];
  if (err != 0) {
    logf_(@"%@: cannot start %@: %s", s.name, argv[0], strerror(err));
    s.pid = 0;
    s.failures++;
    double delay = MIN(60.0, 0.5 * (1 << MIN(s.failures, 7)));
    dispatch_after(dispatch_time(DISPATCH_TIME_NOW, (int64_t)(delay * NSEC_PER_SEC)), dispatch_get_main_queue(), ^{
      if (s.wanted && s.pid == 0 && !stopping) start(s);
    });
    return;
  }
  s.pid = pid;
  logf_(@"%@: started pid %d: %@", s.name, pid, [argv componentsJoinedByString:@" "]);
}

static void stop(Service *s) {
  if (s.pid <= 0) return;
  pid_t pid = s.pid;
  kill(pid, SIGTERM);
  dispatch_after(dispatch_time(DISPATCH_TIME_NOW, 15 * NSEC_PER_SEC), dispatch_get_main_queue(), ^{
    if (s.pid == pid) {
      logf_(@"%@: pid %d ignored SIGTERM for 15 s; killing", s.name, pid);
      kill(pid, SIGKILL);
    }
  });
}

static void maybeExit(void) {
  if (!stopping) return;
  for (Service *s in services.allValues)
    if (s.pid > 0) return;
  logf_(@"all services stopped; exiting");
  exit(0);
}

static void reaped(pid_t pid, int status) {
  Service *s = nil;
  for (Service *c in services.allValues)
    if (c.pid == pid) s = c;
  if (!s) return;
  s.pid = 0;
  NSString *how = WIFSIGNALED(status) ? [NSString stringWithFormat:@"signal %d", WTERMSIG(status)]
                                      : [NSString stringWithFormat:@"status %d", WEXITSTATUS(status)];
  logf_(@"%@: pid %d exited (%@)", s.name, pid, how);
  if (stopping) return maybeExit();
  if (s.next) {  // reload replaced its spec
    s.spec = s.next;
    s.next = nil;
    s.wanted = YES;
    s.failures = 0;
  }
  if (!s.wanted) {
    [services removeObjectForKey:s.name];
    return;
  }
  // Restart: at once after a long run (a deliberate restart: `kill <pid>`),
  // with growing backoff while it keeps failing.
  if (-[s.started timeIntervalSinceNow] > 60) s.failures = 0;
  double delay = s.failures == 0 ? 0.2 : MIN(60.0, 0.5 * (1 << MIN(s.failures, 7)));
  s.failures++;
  dispatch_after(dispatch_time(DISPATCH_TIME_NOW, (int64_t)(delay * NSEC_PER_SEC)), dispatch_get_main_queue(), ^{
    if (s.wanted && s.pid == 0 && !stopping) start(s);
  });
}

static void reload(void) {
  NSDictionary *specs = readSpecs();
  for (Service *s in services.allValues) {
    NSDictionary *want = specs[s.name];
    if ([want isEqual:s.spec]) continue;
    if (s.pid > 0) {
      logf_(@"%@: %@", s.name, want ? @"changed; restarting" : @"removed; stopping");
      s.wanted = NO;
      s.next = want;
      stop(s);
    } else if (want) {
      s.spec = want;
      s.wanted = YES;
      s.failures = 0;
      start(s);
    } else {
      s.wanted = NO;
      [services removeObjectForKey:s.name];
    }
  }
  for (NSString *name in specs) {
    if (services[name]) continue;
    Service *s = [Service new];
    s.name = name;
    s.spec = specs[name];
    s.wanted = YES;
    services[name] = s;
    start(s);
  }
}

static dispatch_source_t onSignal(int sig, void (^h)(void)) {
  // SIGCHLD keeps its default disposition: SIG_IGN would make the kernel
  // reap children itself, and waitpid would never see them exit.
  if (sig != SIGCHLD) signal(sig, SIG_IGN);
  dispatch_source_t src = dispatch_source_create(DISPATCH_SOURCE_TYPE_SIGNAL, sig, 0, dispatch_get_main_queue());
  dispatch_source_set_event_handler(src, h);
  dispatch_resume(src);
  return src;
}

static int supervise(void) {
  NSString *home = NSProcessInfo.processInfo.environment[@"OUTBOARD_HOME"] ?: [NSHomeDirectory() stringByAppendingPathComponent:@".outboard"];
  dir = [home stringByAppendingPathComponent:@"agent"];
  [NSFileManager.defaultManager createDirectoryAtPath:dir withIntermediateDirectories:YES attributes:nil error:nil];
  services = [NSMutableDictionary dictionary];
  logf_(@"outboard-agent %@ pid %d supervising %@/services.json", NSBundle.mainBundle.bundleIdentifier, getpid(), dir);

  static dispatch_source_t srcs[4];
  srcs[0] = onSignal(SIGCHLD, ^{
    int st;
    pid_t p;
    while ((p = waitpid(-1, &st, WNOHANG)) > 0) reaped(p, st);
  });
  srcs[1] = onSignal(SIGHUP, ^{
    logf_(@"SIGHUP: reloading");
    reload();
  });
  void (^term)(void) = ^{
    if (stopping) return;
    logf_(@"stopping all services");
    stopping = YES;
    for (Service *s in services.allValues) stop(s);
    maybeExit();
  };
  srcs[2] = onSignal(SIGTERM, term);
  srcs[3] = onSignal(SIGINT, term);
  reload();
  dispatch_main();
}

// run CMD...: launchd starts Outboard, Outboard starts CMD, so CMD and all its
// children have Outboard's permissions. T3 Code's LaunchAgent runs this way.
static pid_t child;
static void forward(int sig) {
  if (child > 0) kill(child, sig);
}
static int runCommand(char *const argv[]) {
  for (int sig = 1; sig < NSIG; sig++)
    if (sig == SIGTERM || sig == SIGINT || sig == SIGHUP || sig == SIGQUIT || sig == SIGUSR1 || sig == SIGUSR2) signal(sig, forward);
  posix_spawnattr_t at;
  posix_spawnattr_init(&at);
  sigset_t all;
  sigfillset(&all);
  posix_spawnattr_setsigdefault(&at, &all);
  posix_spawnattr_setflags(&at, POSIX_SPAWN_SETSIGDEF);
  int err = posix_spawn(&child, argv[0], NULL, &at, argv, environ);
  if (err) {
    fprintf(stderr, "Outboard: cannot start %s: %s\n", argv[0], strerror(err));
    return 127;
  }
  int st;
  while (waitpid(child, &st, 0) < 0)
    if (errno != EINTR) return 1;
  return WIFSIGNALED(st) ? 128 + WTERMSIG(st) : WEXITSTATUS(st);
}

// macOS gives launchd's children 256 open files; builds, Metro and test
// runners need more. Everything started from here inherits this.
static void raiseFileLimit(void) {
  struct rlimit rl;
  if (getrlimit(RLIMIT_NOFILE, &rl) != 0 || rl.rlim_cur >= 65536) return;
  rl.rlim_cur = MIN((rlim_t)65536, rl.rlim_max);
  setrlimit(RLIMIT_NOFILE, &rl);
}

int main(int argc, const char *argv[]) {
  @autoreleasepool {
    raiseFileLimit();
    if (argc > 2 && strcmp(argv[1], "run") == 0) return runCommand((char *const *)argv + 2);
    if (argc > 1 && strcmp(argv[1], "status") == 0) return printStatus();
    if (argc > 1 && strcmp(argv[1], "request") == 0) {
      // Each call adds this app (switched off) to its list in System Settings
      // and shows macOS's own prompt, so the human only flips two switches.
      CGRequestScreenCaptureAccess();
      AXIsProcessTrustedWithOptions((__bridge CFDictionaryRef) @{(__bridge NSString *)kAXTrustedCheckOptionPrompt : @YES});
      return printStatus();
    }
    if (argc > 1 && (strcmp(argv[1], "netstatus") == 0 || strcmp(argv[1], "request-net") == 0)) {
      if (strcmp(argv[1], "request-net") == 0) requestLocalNetwork(3.0);
      NSMutableDictionary *st = status();
      st[@"local_network"] = localNetwork(argc > 2 ? @(argv[2]) : nil);
      printJSON(st);
      return 0;
    }
    if (argc > 1 && strcmp(argv[1], "prompts") == 0) return printPrompts();
    if (argc > 1) {
      fprintf(stderr, "usage: Outboard [run CMD...|status|request|netstatus|request-net|prompts]\n");
      return 2;
    }
    return supervise();
  }
}

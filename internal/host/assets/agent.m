// Outboard.app/Contents/MacOS/Outboard: the one LaunchAgent outboard installs.
// (Named after the app: macOS names it in "Background Items Added" and Login
// Items by its executable.)
//
// macOS attributes privacy permissions (Screen Recording, Accessibility, Local
// Network) to the *responsible* process: the one launchd started, inherited by
// every child that doesn't disclaim it. This agent is that process for
// everything outboard runs: it supervises pueued (and so every job), the
// virtual display and the prune loop. So:
//
// - grants belong to Outboard.app, not to pueued's Homebrew keg path, and
//   survive pueue upgrades and outboard releases;
// - Outboard.app is signed with a local certificate kept by setup, so the
//   grant's code requirement (identifier + certificate) survives rebuilds of
//   this file too;
// - one background item, whose plist never changes: macOS shows its "Background
//   Items Added" notification once.
//
// It is deliberately small and generic, so it rarely changes:
//
//   outboard-agent            supervise $OUTBOARD_HOME/agent/services.json:
//                             {"services":[{"name","argv":[],"log","env":{}}]}
//                             restart on exit (backoff), SIGHUP reloads (only
//                             changed services restart), SIGTERM stops all.
//                             Writes agent/<name>.pid for each running service.
//   outboard-agent status     print {"screen_recording","accessibility",...}
//   outboard-agent request    ask macOS for both (adds Outboard to both lists
//                             in System Settings, with its prompts), then status
//
// Built and signed by `outboard setup`; see internal/host/agent.go.
#import <Foundation/Foundation.h>
#import <CoreGraphics/CoreGraphics.h>
#import <ApplicationServices/ApplicationServices.h>
#import <spawn.h>
#import <signal.h>
#import <sys/wait.h>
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

static int printStatus(void) {
  NSDictionary *st = @{
    @"bundle" : NSBundle.mainBundle.bundleIdentifier ?: @"",
    @"executable" : NSBundle.mainBundle.executablePath ?: @"",
    @"pid" : @(getpid()),
    @"screen_recording" : CGPreflightScreenCaptureAccess() ? @YES : @NO,
    @"accessibility" : AXIsProcessTrusted() ? @YES : @NO,
  };
  NSData *d = [NSJSONSerialization dataWithJSONObject:st options:NSJSONWritingSortedKeys error:nil];
  printf("%s\n", [[NSString alloc] initWithData:d encoding:NSUTF8StringEncoding].UTF8String);
  fflush(stdout);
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

static NSString *pidPath(Service *s) { return [dir stringByAppendingPathComponent:[s.name stringByAppendingString:@".pid"]]; }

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
  [[NSString stringWithFormat:@"%d\n", pid] writeToFile:pidPath(s) atomically:YES encoding:NSUTF8StringEncoding error:nil];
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
  [NSFileManager.defaultManager removeItemAtPath:pidPath(s) error:nil];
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

int main(int argc, const char *argv[]) {
  @autoreleasepool {
    if (argc > 1 && strcmp(argv[1], "status") == 0) return printStatus();
    if (argc > 1 && strcmp(argv[1], "request") == 0) {
      // Each call adds this app (switched off) to its list in System Settings
      // and shows macOS's own prompt, so the human only flips two switches.
      CGRequestScreenCaptureAccess();
      AXIsProcessTrustedWithOptions((__bridge CFDictionaryRef) @{(__bridge NSString *)kAXTrustedCheckOptionPrompt : @YES});
      return printStatus();
    }
    if (argc > 1) {
      fprintf(stderr, "usage: outboard-agent [status|request]\n");
      return 2;
    }
    return supervise();
  }
}

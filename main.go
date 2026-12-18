package main

import (
 "bytes"
 "context"
 "crypto/rand"
 "crypto/sha256"
 "crypto/subtle"
 "encoding/hex"
 "encoding/base64"
 "encoding/json"
 "errors"
 "fmt"
 "io"
 "html/template"
 "log"
 "net/http"
 "net/url"
 "os"
 "os/signal"
 "strings"
 "sync"
 "syscall"
 "time"
)
const maxBody=8<<20
const chunkSize=32<<10
const heartbeatTimeout=30*time.Second
const maxStreams=8
type job struct { ID, Method, Query string; Header http.Header; Body []byte }
type frame struct { Status int; Header http.Header; Data []byte; End, Abort bool }
type pending struct { job job; frames chan frame; done, alive, claimed, handoffFailed chan struct{}; claimOnce sync.Once }
type relay struct { agentKey,clientKey string; mu sync.Mutex; active map[string]*pending; queue chan *pending; slots, streams chan struct{}; oauth *oauthState }
func secret(name string) string {
 s:=os.Getenv(name)
 if strings.TrimSpace(s)=="" {log.Fatalf("%s must not be empty",name)}
 return s
}
func authorized(w http.ResponseWriter,r *http.Request,key string) bool {
 if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")),[]byte("Bearer "+key))!=1 {
 w.Header().Set("WWW-Authenticate","Bearer realm=\"Roblox MCP relay\""); http.Error(w,"unauthorized",401); return false
 }
 return true
}
func headers(h http.Header) http.Header {
 out:=h.Clone()
 for _,v:=range h.Values("Connection"){for _,s:=range strings.Split(v,","){out.Del(strings.TrimSpace(s))}}
 for _,s:=range []string{"Connection","Proxy-Connection","Keep-Alive","Proxy-Authenticate","Proxy-Authorization","Te","Trailer","Transfer-Encoding","Upgrade","Authorization","Cookie","Set-Cookie","Content-Length","Origin","Referer","Forwarded","X-Forwarded-For","X-Forwarded-Host","X-Forwarded-Proto"}{out.Del(s)}
 return out
}
func newID() string { b:=make([]byte,16); if _,e:=rand.Read(b);e!=nil{panic(e)}; return hex.EncodeToString(b)}
func (s *relay) mcp(w http.ResponseWriter,r *http.Request){
 if s.oauth!=nil{if !s.oauth.authorized(w,r){return}}else if !authorized(w,r,s.clientKey){return}
 if origin:=r.Header.Get("Origin");origin!=""&&origin!="https://chatgpt.com"{log.Print("MCP rejected untrusted Origin");http.Error(w,"browser origin not allowed",403);return}
 if r.Method!="POST"&&r.Method!="GET"&&r.Method!="DELETE"{http.Error(w,"method not allowed",405);return}
 select{case s.slots<-struct{}{}:defer func(){<-s.slots}();default:http.Error(w,"relay busy",503);return}
 if r.Method=="GET"{select{case s.streams<-struct{}{}:defer func(){<-s.streams}();default:http.Error(w,"stream limit reached",503);return}}
 body,e:=io.ReadAll(http.MaxBytesReader(w,r.Body,maxBody)); if e!=nil{var tooLarge *http.MaxBytesError;if errors.As(e,&tooLarge){http.Error(w,"oversized request",413)}else{http.Error(w,"request body read failed",400)};return}
 rpcMethod:="unknown"
 if r.Method=="POST"{var envelope struct{Method string};if json.Unmarshal(body,&envelope)==nil{switch envelope.Method{case "initialize","notifications/initialized","tools/list","tools/call","ping","resources/list","resources/templates/list","prompts/list":rpcMethod=envelope.Method;default:rpcMethod="other"}}}else{rpcMethod=r.Method}
 log.Printf("MCP authenticated request: %s session_present=%t",rpcMethod,r.Header.Get("Mcp-Session-Id")!="")
 p:=&pending{job:job{newID(),r.Method,r.URL.RawQuery,headers(r.Header),body},frames:make(chan frame,8),done:make(chan struct{}),alive:make(chan struct{},1),claimed:make(chan struct{}),handoffFailed:make(chan struct{},1)}
 s.mu.Lock();s.active[p.job.ID]=p;s.mu.Unlock()
 defer func(){close(p.done);s.mu.Lock();delete(s.active,p.job.ID);s.mu.Unlock()}()
 wait:=time.NewTimer(12*time.Second);defer wait.Stop()
 select{case s.queue<-p:case <-wait.C:log.Printf("MCP %s failed: agent unavailable",rpcMethod);http.Error(w,"agent unavailable",503);return;case <-r.Context().Done():return}
 ack:=time.NewTimer(75*time.Second);defer ack.Stop()
 select{case <-p.claimed:case <-p.handoffFailed:log.Printf("MCP %s failed: agent handoff",rpcMethod);http.Error(w,"agent handoff failed",502);return;case <-ack.C:log.Printf("MCP %s failed: agent acknowledgment timeout",rpcMethod);http.Error(w,"agent did not acknowledge job",504);return;case <-r.Context().Done():return}
 first:=time.NewTimer(110*time.Second);defer first.Stop()
 idle:=time.NewTimer(heartbeatTimeout);defer idle.Stop()
 resetIdle:=func(){if !idle.Stop(){select{case <-idle.C:default:}};idle.Reset(heartbeatTimeout)}
 var f frame
 waiting:
 for{select{case f=<-p.frames:resetIdle();break waiting;case <-p.alive:resetIdle();case <-idle.C:http.Error(w,"agent heartbeat lost",504);return;case <-first.C:http.Error(w,"agent response timeout",504);return;case <-r.Context().Done():return}}
 if f.Abort{log.Printf("MCP %s failed: upstream aborted",rpcMethod);http.Error(w,"upstream aborted",502);return}
 if f.Status<200||f.Status>599{http.Error(w,"invalid upstream response",502);return}
 log.Printf("MCP %s upstream HTTP %d session_present=%t",rpcMethod,f.Status,f.Header.Get("Mcp-Session-Id")!="")
 for k,vs:=range headers(f.Header){for _,v:=range vs{w.Header().Add(k,v)}}
 rc:=http.NewResponseController(w)
 _=rc.SetWriteDeadline(time.Now().Add(20*time.Second))
 w.Header().Set("Cache-Control","no-store");w.WriteHeader(f.Status)
 if e:=rc.Flush();e!=nil{panic(http.ErrAbortHandler)}
 _=rc.SetWriteDeadline(time.Time{})
 writeFrame:=func(f frame){
 if f.Abort{panic(http.ErrAbortHandler)}
 if len(f.Data)>0{_=rc.SetWriteDeadline(time.Now().Add(20*time.Second));if _,e:=w.Write(f.Data);e!=nil{panic(http.ErrAbortHandler)};if e:=rc.Flush();e!=nil{panic(http.ErrAbortHandler)};_=rc.SetWriteDeadline(time.Time{})}
 }
 writeFrame(f);if f.End{return}
 for{select{case <-r.Context().Done():return;case <-p.alive:resetIdle();case <-idle.C:panic(http.ErrAbortHandler);case f=<-p.frames:resetIdle();writeFrame(f);if f.End{return}}}
}
func (s *relay) poll(w http.ResponseWriter,r *http.Request){
 if !authorized(w,r,s.agentKey){return}
 if r.Method!="GET"{http.Error(w,"method",405);return}
 t:=time.NewTimer(20*time.Second);defer t.Stop()
 for{select{case <-r.Context().Done():return;case <-t.C:w.WriteHeader(204);return;case p:=<-s.queue:
 select{case <-p.done:continue;default:}
 w.Header().Set("Content-Type","application/json");_=http.NewResponseController(w).SetWriteDeadline(time.Now().Add(50*time.Second));if e:=json.NewEncoder(w).Encode(p.job);e!=nil{select{case p.handoffFailed<-struct{}{}:default:}};return}}
}
func (s *relay) reply(w http.ResponseWriter,r *http.Request){
 if !authorized(w,r,s.agentKey){return}
 id:=strings.TrimPrefix(r.URL.Path,"/agent/reply/")
 s.mu.Lock();p:=s.active[id];s.mu.Unlock()
 if p==nil{http.Error(w,"request ended",410);return}
 select{case <-p.done:http.Error(w,"request ended",410);return;default:}
 if r.Method=="PUT"{won:=false;p.claimOnce.Do(func(){won=true;close(p.claimed)});if !won{http.Error(w,"already claimed",409);return};w.WriteHeader(204);return}
 select{case <-p.claimed:default:http.Error(w,"job not acknowledged",409);return}
 if r.Method=="GET"{select{case p.alive<-struct{}{}:default:};w.WriteHeader(204);return}
 if r.Method!="POST"{http.Error(w,"method",405);return}
 var f frame
 if e:=json.NewDecoder(http.MaxBytesReader(w,r.Body,256<<10)).Decode(&f);e!=nil||len(f.Data)>chunkSize{http.Error(w,"bad frame",400);return}
 select{case <-p.done:http.Error(w,"request ended",410);case <-r.Context().Done():case p.frames<-f:w.WriteHeader(204)}
}
func server(){
 s:=&relay{agentKey:secret("AGENT_TOKEN"),clientKey:secret("MCP_TOKEN"),active:make(map[string]*pending),queue:make(chan *pending),slots:make(chan struct{},32),streams:make(chan struct{},maxStreams)}
 mux:=http.NewServeMux()
 s.oauth=configureOAuth(mux,s.agentKey,s.clientKey)
 mux.HandleFunc("/healthz",func(w http.ResponseWriter,r *http.Request){w.Write([]byte("ok"))})
 mux.HandleFunc("/mcp",s.mcp);mux.HandleFunc("/agent/poll",s.poll);mux.HandleFunc("/agent/reply/",s.reply)
 port:=os.Getenv("PORT");if port==""{port="8001"}
 log.Fatal((&http.Server{Addr:":"+port,Handler:mux,ReadHeaderTimeout:10*time.Second,IdleTimeout:65*time.Second,MaxHeaderBytes:64<<10}).ListenAndServe())
}
func remoteRequest(ctx context.Context,c *http.Client,method,endpoint,key string,body io.Reader)(*http.Response,error){
 req,e:=http.NewRequestWithContext(ctx,method,endpoint,body);if e!=nil{return nil,e}
 req.Header.Set("Authorization","Bearer "+key);if body!=nil{req.Header.Set("Content-Type","application/json")};return c.Do(req)
}
func runJob(parent context.Context,c,local *http.Client,base,key,upstream string,j job){
 ctx,cancel:=context.WithCancel(parent);defer cancel()
 endpoint:=base+"/agent/reply/"+j.ID
 ackCtx,ackCancel:=context.WithTimeout(ctx,10*time.Second);ack,ackErr:=remoteRequest(ackCtx,c,"PUT",endpoint,key,nil);if ackErr!=nil{ackCancel();return};ack.Body.Close();ackCancel();if ack.StatusCode!=204{return}
 send:=func(f frame)bool{b,e:=json.Marshal(f);if e!=nil{return false};sub,stop:=context.WithTimeout(ctx,45*time.Second);defer stop();res,e:=remoteRequest(sub,c,"POST",endpoint,key,bytes.NewReader(b));if e!=nil{return false};res.Body.Close();return res.StatusCode==204}
 go func(){ticker:=time.NewTicker(10*time.Second);defer ticker.Stop();for{select{case <-ctx.Done():return;case <-ticker.C:
 sub,stop:=context.WithTimeout(ctx,8*time.Second);r,e:=remoteRequest(sub,c,"GET",endpoint,key,nil);if e==nil{r.Body.Close();if r.StatusCode==410{stop();cancel();return}};stop()}}}()
 target:=upstream;if j.Query!=""{target+="?"+j.Query}
 req,e:=http.NewRequestWithContext(ctx,j.Method,target,bytes.NewReader(j.Body));if e!=nil{send(frame{Status:502,End:true});return}
 req.Header=headers(j.Header)
 res,e:=local.Do(req);if e!=nil{send(frame{Status:502,Header:http.Header{"Content-Type":{"text/plain"}},Data:[]byte("local MCP unavailable"),End:true});return}
 defer res.Body.Close()
 if !send(frame{Status:res.StatusCode,Header:headers(res.Header)}){return}
 b:=make([]byte,chunkSize)
 for{n,e:=res.Body.Read(b);if n>0&&!send(frame{Data:b[:n]}){return};if e!=nil{if !errors.Is(e,io.EOF){log.Print("local stream interrupted");send(frame{Abort:true});return};send(frame{End:true});return}}
}
func agent(){
 key:=secret("AGENT_TOKEN");base:=strings.TrimRight(os.Getenv("RELAY_URL"),"/");u,e:=url.Parse(base)
 if e!=nil||u.Host==""||(u.Scheme!="https"&&!(u.Scheme=="http"&&(u.Hostname()=="127.0.0.1"||u.Hostname()=="localhost"))){log.Fatal("RELAY_URL must be HTTPS (HTTP allowed only for local testing)")}
 upstream:="http://127.0.0.1:8000/mcp"
 if v:=os.Getenv("LOCAL_MCP_URL");v!=""{u,e:=url.Parse(v);if e!=nil||u.Scheme!="http"||u.Hostname()!="127.0.0.1"||u.Path!="/mcp"||u.RawQuery!=""||u.User!=nil{log.Fatal("LOCAL_MCP_URL must be loopback HTTP /mcp")};upstream=v}
 ctx,stop:=signal.NotifyContext(context.Background(),os.Interrupt,syscall.SIGTERM);defer stop()
 noRedirect:=func(*http.Request,[]*http.Request)error{return http.ErrUseLastResponse}
 transport:=http.DefaultTransport.(*http.Transport).Clone();transport.ResponseHeaderTimeout=30*time.Second
 c:=&http.Client{CheckRedirect:noRedirect,Transport:transport}
 local:=&http.Client{CheckRedirect:noRedirect,Transport:&http.Transport{ResponseHeaderTimeout:90*time.Second,DisableCompression:true}}
 slots:=make(chan struct{},32);log.Print("agent started; polling relay")
 for ctx.Err()==nil{
 select{case slots<-struct{}{}:case <-ctx.Done():return}
 sub,cancel:=context.WithTimeout(ctx,75*time.Second)
 r,e:=remoteRequest(sub,c,"GET",base+"/agent/poll",key,nil)
 if e==nil&&r.StatusCode==200{var j job;e=json.NewDecoder(io.LimitReader(r.Body,12<<20)).Decode(&j);r.Body.Close();cancel();if e==nil{go func(){defer func(){<-slots}();runJob(ctx,c,local,base,key,upstream,j)}();continue};log.Printf("job decode failed: %v",e)} else if e==nil{r.Body.Close();if r.StatusCode==204{cancel();<-slots;continue};log.Printf("poll status %d",r.StatusCode)}
 cancel();<-slots;select{case <-ctx.Done():return;case <-time.After(3*time.Second):}
 }
}
func main(){
 if len(os.Args)==1 && os.Getenv("PORT")!=""{server();return}
 if len(os.Args)!=2{fmt.Fprintln(os.Stderr,"usage: relay server|agent");os.Exit(2)}
 switch os.Args[1]{case "server":server();case "agent":agent();default:log.Fatal("unknown mode")}
}


// Single-owner OAuth authorization server. Secrets are configured out of band.
// Access, refresh, authorization-code and approval state are process-local.
const oauthIssuer = "https://roblox-mcp-relay.onrender.com"
const oauthResource = oauthIssuer+"/mcp"
const oauthRedirect = "https://chatgpt.com/connector/oauth/fcWmA0AH_ImX"
const stableOAuthRedirect = "https://chatgpt.com/connector_platform_oauth_redirect"
const claudeOAuthRedirect = "https://claude.ai/api/mcp/auth_callback"
const oauthClientID = "animan-chatgpt"
const oauthScope = "roblox.access"
const metadataPath = "/.well-known/oauth-protected-resource"

type oauthGrant struct {
 expires time.Time
 state, challenge, browser, redirect string
}
type oauthState struct {
 mu sync.Mutex
 clientSecret, approvalSecret string
 tokenStore *oauthTokenStore
 pending, codes map[string]oauthGrant
 access, refresh map[string]time.Time
 failUntil time.Time
 failures int
}
func constantMatch(a,b string)bool{
 x,y:=sha256.Sum256([]byte(a)),sha256.Sum256([]byte(b))
 return subtle.ConstantTimeCompare(x[:],y[:])==1
}
func tokenHash(s string)string{h:=sha256.Sum256([]byte(s));return hex.EncodeToString(h[:])}
func randomToken()string{return newID()+newID()}
func oauthJSON(w http.ResponseWriter,status int,v any){
 w.Header().Set("Content-Type","application/json")
 w.Header().Set("Cache-Control","no-store")
 w.Header().Set("Pragma","no-cache")
 w.Header().Set("X-Content-Type-Options","nosniff")
 w.WriteHeader(status);_=json.NewEncoder(w).Encode(v)
}
func oauthError(w http.ResponseWriter,status int,code string){
 log.Printf("OAuth error: status=%d code=%s",status,code)
 oauthJSON(w,status,map[string]string{"error":code})
}
func configureOAuth(mux *http.ServeMux,agent,legacy string)*oauthState{
 client,approval:=os.Getenv("OAUTH_CLIENT_SECRET"),os.Getenv("OAUTH_APPROVAL_SECRET")
 if client==""&&approval==""{log.Print("OAuth not configured; legacy MCP bearer authentication active");return nil}
 if client==""{client=approval}
 if approval==""{approval=client}
 o:=&oauthState{clientSecret:client,approvalSecret:approval,pending:make(map[string]oauthGrant),codes:make(map[string]oauthGrant),access:make(map[string]time.Time),refresh:make(map[string]time.Time)}
 if dsn:=os.Getenv("OAUTH_DATABASE_URL");dsn!="" {
 store,err:=openOAuthTokenStore(dsn)
 if err!=nil {log.Fatal(err)}
 o.tokenStore=store
 log.Print("OAuth persistent token storage enabled")
 }
 metadata:=func(w http.ResponseWriter,r *http.Request){
 log.Printf("OAuth resource metadata: %s",r.Method)
 if r.Method!="GET"&&r.Method!="HEAD"{w.WriteHeader(405);return}
 oauthJSON(w,200,map[string]any{"resource":oauthResource,"authorization_servers":[]string{oauthIssuer},"scopes_supported":[]string{oauthScope},"bearer_methods_supported":[]string{"header"}})
 }
 mux.HandleFunc(metadataPath,metadata)
 mux.HandleFunc("/.well-known/oauth-protected-resource/mcp",metadata)
 mux.HandleFunc("/.well-known/oauth-authorization-server",func(w http.ResponseWriter,r *http.Request){
 log.Printf("OAuth server metadata: %s",r.Method)
 if r.Method!="GET"&&r.Method!="HEAD"{w.WriteHeader(405);return}
 oauthJSON(w,200,map[string]any{
 "issuer":oauthIssuer,"authorization_response_iss_parameter_supported":true,"authorization_endpoint":oauthIssuer+"/oauth/authorize","token_endpoint":oauthIssuer+"/oauth/token",
 "response_types_supported":[]string{"code"},"grant_types_supported":[]string{"authorization_code","refresh_token"},
 "code_challenge_methods_supported":[]string{"S256"},"token_endpoint_auth_methods_supported":[]string{"client_secret_post","client_secret_basic"},
 "scopes_supported":[]string{oauthScope},
 })
 })
 mux.HandleFunc("/oauth/authorize",o.authorize)
 mux.HandleFunc("/oauth/token",o.token)
 log.Print("OAuth enabled; legacy MCP bearer authentication disabled")
 return o
}
func(o *oauthState) prune(now time.Time){
 for k,v:=range o.pending{if !now.Before(v.expires){delete(o.pending,k)}}
 for k,v:=range o.codes{if !now.Before(v.expires){delete(o.codes,k)}}
 for k,v:=range o.access{if !now.Before(v){delete(o.access,k)}}
 for k,v:=range o.refresh{if !now.Before(v){delete(o.refresh,k)}}
 if !now.Before(o.failUntil){o.failures=0}
}
func(o *oauthState) authorized(w http.ResponseWriter,r *http.Request)bool{
 header:=r.Header.Get("Authorization")
 if strings.HasPrefix(header,"Bearer "){
 raw:=strings.TrimPrefix(header,"Bearer ")
 if len(raw)==64{
 key:=tokenHash(raw)
 var valid bool
 if o.tokenStore!=nil {
 var err error
 valid,err=o.tokenStore.validAccess(r.Context(),key,time.Now())
 if err!=nil{oauthError(w,503,"temporarily_unavailable");return false}
 }else{
 o.mu.Lock();until,ok:=o.access[key];o.mu.Unlock()
 valid=ok&&time.Now().Before(until)
 }
 if valid{log.Printf("MCP OAuth accepted: %s",r.Method);return true}
 }}
 log.Printf("MCP OAuth denied: %s bearer_present=%t",r.Method,header!="")
 challenge:="Bearer resource_metadata=\""+oauthIssuer+metadataPath+"\", scope=\""+oauthScope+"\""
 if header!=""{challenge+=", error=\"invalid_token\""}
 w.Header().Set("WWW-Authenticate",challenge)
 http.Error(w,"OAuth authorization required",401);return false
}
func validPKCE(s string)bool{
 if len(s)<43||len(s)>128{return false}
 for _,ch:=range s{
 if !(ch>='a'&&ch<='z'||ch>='A'&&ch<='Z'||ch>='0'&&ch<='9'||strings.ContainsRune("-._~",ch)){return false}
 }
 return true
}
func validRedirect(s string)bool{return s==oauthRedirect||s==stableOAuthRedirect||s==claudeOAuthRedirect}
func oauthCallback(w http.ResponseWriter,r *http.Request,redirect,state,code,problem string){
 if !validRedirect(redirect){oauthError(w,400,"invalid_request");return}
 dest,_:=url.Parse(redirect);q:=dest.Query();q.Set("iss",oauthIssuer);q.Set("state",state)
 if problem!=""{q.Set("error",problem)}else{q.Set("code",code)}
 dest.RawQuery=q.Encode();http.Redirect(w,r,dest.String(),http.StatusSeeOther)
}
func validResource(s string)bool{return s==""||s==oauthResource}
func validScope(s string)bool{return s==""||strings.TrimSpace(s)==oauthScope}
var approvePage=template.Must(template.New("approve").Parse("<!doctype html>\n<html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width, initial-scale=1\"><title>Roblox Studio Relay · Authorization</title><style>\n:root{color-scheme:dark;font-family:system-ui,-apple-system,BlinkMacSystemFont,\"Segoe UI\",sans-serif;background:#0a1016;color:#ecf3f5}*{box-sizing:border-box}body{margin:0;min-height:100vh;display:grid;place-items:center;padding:24px;background:radial-gradient(ellipse at 50% 0%,#12302f 0,transparent 58%),#0a1016}main{width:min(100%,440px);background:#131d25;border:1px solid #2b3a43;border-radius:22px;padding:32px;box-shadow:0 24px 80px #0006}header{display:flex;align-items:center;gap:12px;margin-bottom:28px}.logo{width:48px;height:48px;display:grid;place-items:center;border-radius:14px;background:#173b38;color:#62e6c7;font-size:25px;font-weight:700}.brand{font-size:15px;font-weight:650}.small{font-size:12px;color:#9aadb8;margin-top:3px}h1{font-size:26px;line-height:1.2;letter-spacing:-.6px;margin:0 0 12px}p{color:#b4c2cc;font-size:14px;line-height:1.6;margin:0 0 18px}.permissions{background:#0e171e;border:1px solid #25343e;border-radius:12px;padding:16px;margin:20px 0}.permissions strong{font-size:12px;text-transform:uppercase;letter-spacing:.08em;color:#a8b9c3}.permissions ul{list-style:none;padding:0;margin:10px 0 0}.permissions li{font-size:14px;line-height:1.5;margin:7px 0}.permissions li:before{content:\"✓\";color:#62e6c7;margin-right:9px}label{display:block;font-size:13px;font-weight:600;margin-bottom:8px}input[type=password]{width:100%;border:1px solid #42545f;background:#0a1219;color:#fff;border-radius:10px;padding:13px;font:inherit;outline:none}input:focus{border-color:#62e6c7;box-shadow:0 0 0 3px #62e6c722}.actions{display:grid;gap:8px;margin-top:20px}button{cursor:pointer;border-radius:10px;padding:13px;font:inherit;font-weight:650;border:1px solid transparent}.primary{background:#62e6c7;color:#071b18}.primary:hover{background:#91f2dc}.secondary{background:transparent;color:#b4c2cc;border-color:#34444f}.secondary:hover{background:#1c2932}footer{text-align:center;font-size:12px;color:#8296a3;margin-top:23px;line-height:1.6}.notice{padding:13px;border:1px solid #705345;background:#30231f;color:#ffd0b9;border-radius:10px;font-size:14px;margin:16px 0}@media(max-width:480px){main{padding:24px}body{padding:14px}}\n</style></head><body><main><header><div class=\"logo\" aria-hidden=\"true\">↗</div><div><div class=\"brand\">Roblox Studio Relay</div><div class=\"small\">Private OAuth connection</div></div></header>{{if .Error}}<h1>Start a new connection</h1><div class=\"notice\" role=\"alert\">{{.Error}}</div><p>Return to your connector and select Connect again to open a fresh authorization session.</p>{{else}}<h1>Connect to {{.ClientName}}</h1><p>Authorize {{.ClientName}} to access your running Roblox Studio session.</p><div class=\"permissions\"><strong>Requested access</strong><ul><li>Read your open project and its contents</li><li>Run Studio tools and make project changes</li></ul></div><form method=\"post\" action=\"/oauth/authorize\"><input type=\"hidden\" name=\"transaction\" value=\"{{.Transaction}}\"><label for=\"approval\">Private approval secret</label><input id=\"approval\" type=\"password\" name=\"approval\" required autocomplete=\"off\" placeholder=\"Enter your approval secret\"><div class=\"actions\"><button class=\"primary\" type=\"submit\" name=\"decision\" value=\"allow\">Authorize connection</button><button class=\"secondary\" type=\"submit\" name=\"decision\" value=\"deny\" formnovalidate>Cancel</button></div></form>{{end}}<footer>Only approve a connection you initiated.<br>Your approval secret stays on this relay.</footer></main></body></html>"))
type approvalView struct { Transaction, Error, ClientName string }
func renderApproval(w http.ResponseWriter,status int,view approvalView){
 w.Header().Set("Content-Type","text/html; charset=utf-8")
 w.WriteHeader(status)
 if e:=approvePage.Execute(w,view);e!=nil{log.Print("OAuth approval template rendering failed")}
}
func expiredApproval(w http.ResponseWriter,reason string){
 log.Printf("OAuth approval session invalid: %s",reason)
 renderApproval(w,400,approvalView{Error:"This authorization session has expired or was already submitted."})
}
func(o *oauthState) authorize(w http.ResponseWriter,r *http.Request){
 log.Printf("OAuth authorize: %s",r.Method)
 w.Header().Set("Cache-Control","no-store")
 w.Header().Set("Referrer-Policy","no-referrer")
 w.Header().Set("X-Frame-Options","DENY")
 w.Header().Set("Content-Security-Policy","default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https://chatgpt.com https://claude.ai; frame-ancestors 'none'; base-uri 'none'")
 w.Header().Set("X-Content-Type-Options","nosniff")
 now:=time.Now()
 switch r.Method{
 case "GET":
 q:=r.URL.Query()
 challenge:=q.Get("code_challenge")
 decoded,e:=base64.RawURLEncoding.DecodeString(challenge)
 if len(r.URL.RawQuery)>8192||q.Get("client_id")!=oauthClientID||!validRedirect(q.Get("redirect_uri")){
 log.Print("OAuth authorize rejected: invalid client or redirect");oauthError(w,400,"invalid_request");return
 }
 redirect,state:=q.Get("redirect_uri"),q.Get("state")
 if len(state)==0||len(state)>1024{oauthError(w,400,"invalid_request");return}
 if q.Get("response_type")!="code"{oauthCallback(w,r,redirect,state,"","unsupported_response_type");return}
 if q.Get("code_challenge_method")!="S256"||e!=nil||len(decoded)!=32||len(challenge)!=43{log.Print("OAuth authorize rejected: PKCE");oauthCallback(w,r,redirect,state,"","invalid_request");return}
 if !validResource(q.Get("resource")){log.Print("OAuth authorize rejected: resource");oauthCallback(w,r,redirect,state,"","invalid_target");return}
 if !validScope(q.Get("scope")){log.Print("OAuth authorize rejected: scope");oauthCallback(w,r,redirect,state,"","invalid_scope");return}
 txn,browser:=randomToken(),randomToken()
 o.mu.Lock();o.prune(now)
 if len(o.pending)>=128{o.mu.Unlock();oauthCallback(w,r,redirect,state,"","temporarily_unavailable");return}
 o.pending[tokenHash(txn)]=oauthGrant{expires:now.Add(5*time.Minute),state:state,challenge:challenge,browser:tokenHash(browser),redirect:redirect}
 o.mu.Unlock()
 http.SetCookie(w,&http.Cookie{Name:"oauth_browser",Value:browser,Path:"/oauth/authorize",Secure:true,HttpOnly:true,SameSite:http.SameSiteLaxMode,MaxAge:300})
 clientName:="ChatGPT";if redirect==claudeOAuthRedirect{clientName="Claude"}
 renderApproval(w,200,approvalView{Transaction:txn,ClientName:clientName})
 case "POST":
 r.Body=http.MaxBytesReader(w,r.Body,8192)
 if e:=r.ParseForm();e!=nil{oauthError(w,400,"invalid_request");return}
 cookie,e:=r.Cookie("oauth_browser");if e!=nil{expiredApproval(w,"missing browser cookie");return}
 txn:=tokenHash(r.PostForm.Get("transaction"))
 o.mu.Lock();o.prune(now)
 p,ok:=o.pending[txn]
 if !ok||!constantMatch(p.browser,tokenHash(cookie.Value)){o.mu.Unlock();expiredApproval(w,"expired, consumed or browser mismatch");return}
 delete(o.pending,txn)
 if r.PostForm.Get("decision")=="deny"{o.mu.Unlock();oauthCallback(w,r,p.redirect,p.state,"","access_denied");return}
 if o.failures>=10&&now.Before(o.failUntil){o.mu.Unlock();oauthCallback(w,r,p.redirect,p.state,"","temporarily_unavailable");return}
 if !constantMatch(r.PostForm.Get("approval"),o.approvalSecret){
 if o.failures==0{o.failUntil=now.Add(time.Minute)}
 o.failures++;o.mu.Unlock()
 log.Print("OAuth approval denied");oauthCallback(w,r,p.redirect,p.state,"","access_denied");return
 }
 if len(o.codes)>=128{o.mu.Unlock();oauthCallback(w,r,p.redirect,p.state,"","temporarily_unavailable");return}
 code:=randomToken();p.expires=now.Add(2*time.Minute);p.browser="";o.codes[tokenHash(code)]=p
 o.mu.Unlock()
 http.SetCookie(w,&http.Cookie{Name:"oauth_browser",Value:"",Path:"/oauth/authorize",Secure:true,HttpOnly:true,SameSite:http.SameSiteLaxMode,MaxAge:-1})
 log.Printf("OAuth approval granted; redirecting to registered callback %s",p.redirect)
 oauthCallback(w,r,p.redirect,p.state,code,"")
 default:w.WriteHeader(405)
 }
}
func(o *oauthState) token(w http.ResponseWriter,r *http.Request){
 log.Printf("OAuth token endpoint: %s",r.Method)
 if r.Method!="POST"{w.WriteHeader(405);return}
 r.Body=http.MaxBytesReader(w,r.Body,16384)
 if e:=r.ParseForm();e!=nil{oauthError(w,400,"invalid_request");return}
 q:=r.PostForm
 id,clientSecret:=q.Get("client_id"),q.Get("client_secret")
 if r.Header.Get("Authorization")!=""{
 rawID,rawSecret,ok:=r.BasicAuth()
 if !ok||q.Get("client_secret")!=""{oauthError(w,401,"invalid_client");return}
 decodedID,e1:=url.QueryUnescape(rawID);decodedSecret,e2:=url.QueryUnescape(rawSecret)
 if e1!=nil||e2!=nil||(id!=""&&id!=decodedID){oauthError(w,401,"invalid_client");return}
 id,clientSecret=decodedID,decodedSecret
 }
 if !constantMatch(id,oauthClientID)||!constantMatch(clientSecret,o.clientSecret){oauthError(w,401,"invalid_client");return}
 if !validResource(q.Get("resource")){oauthError(w,400,"invalid_target");return}
 if !validScope(q.Get("scope")){oauthError(w,400,"invalid_scope");return}
 now:=time.Now()
 o.mu.Lock();defer o.mu.Unlock();o.prune(now)
 if len(o.access)>=256||len(o.refresh)>=256{oauthError(w,503,"temporarily_unavailable");return}
 var codeKey,oldRefresh string
 switch q.Get("grant_type"){
 case "authorization_code":
 key:=tokenHash(q.Get("code"));p,ok:=o.codes[key]
 verifier:=q.Get("code_verifier");sum:=sha256.Sum256([]byte(verifier))
 if !ok||q.Get("redirect_uri")!=p.redirect||!validPKCE(verifier)||!constantMatch(base64.RawURLEncoding.EncodeToString(sum[:]),p.challenge){oauthError(w,400,"invalid_grant");return}
 codeKey=key
 case "refresh_token":
 oldRefresh=tokenHash(q.Get("refresh_token"))
 if o.tokenStore==nil {
 if _,ok:=o.refresh[oldRefresh];!ok{oauthError(w,400,"invalid_grant");return}
 }
 default:oauthError(w,400,"unsupported_grant_type");return
 }
 access,refresh:=randomToken(),randomToken()
 if o.tokenStore!=nil{
 err:=o.tokenStore.issue(r.Context(),oldRefresh,tokenHash(access),tokenHash(refresh),now)
 if errors.Is(err,errInvalidRefresh){oauthError(w,400,"invalid_grant");return}
 if err!=nil{oauthError(w,503,"temporarily_unavailable");return}
 }else{
 delete(o.refresh,oldRefresh)
 o.access[tokenHash(access)]=now.Add(time.Hour)
 o.refresh[tokenHash(refresh)]=now.Add(7*24*time.Hour)
 }
 if codeKey!=""{delete(o.codes,codeKey)}
 log.Print("OAuth token issued")
 oauthJSON(w,200,map[string]any{"access_token":access,"token_type":"Bearer","expires_in":3600,"refresh_token":refresh,"scope":oauthScope})
}

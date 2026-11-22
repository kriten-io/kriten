package main

import (
	"fmt"
	"log"
	"net"
	"path/filepath"
	"time"

	"github.com/kriten-io/kriten/config"
	"github.com/kriten-io/kriten/controllers"
	"github.com/kriten-io/kriten/grpcserver"
	"github.com/kriten-io/kriten/middlewares"
	"github.com/kriten-io/kriten/services"

	docs "github.com/kriten-io/kriten/docs"

	swaggerfiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"
)

var (
	router     *gin.Engine
	as         services.AuthService
	rs         services.RunnerService
	ts         services.TaskService
	js         services.JobService
	us         services.UserService
	ats        services.ApiTokenService
	ws         services.WebhookService
	ss         services.SchedulerService
	ms         services.McpService
	gs         services.GroupService
	als        services.AuditService
	rls        services.RoleService
	ac         controllers.AuthController
	alc        controllers.AuditController
	rc         controllers.RunnerController
	tc         controllers.TaskController
	jc         controllers.JobController
	uc         controllers.UserController
	atc        controllers.ApiTokenController
	wc         controllers.WebhookController
	sc         controllers.SchedulerController
	mc         controllers.McpController
	gc         controllers.GroupController
	rlc        controllers.RoleController
	conf       config.Config
	kubeConfig *rest.Config
	// es         helpers.ElasticSearch
	db *gorm.DB

	GitBranch string
)

var authProviders = []string{"local", "active_directory"}

func init() {
	// Loading env variables and creating the config
	err := godotenv.Load(".env")
	if err != nil {
		log.Fatal("Error loading .env file")
	}
	conf = config.NewConfig(GitBranch)

	// Retrieving k8s clientset
	if conf.Environment == "production" {
		// creates the in-cluster config
		kubeConfig, err = rest.InClusterConfig()
		if err != nil {
			panic(err.Error())
		}
	} else {
		// Kubeconfig file will be fetched from the home folder for development purpose.
		home := homedir.HomeDir()
		configPath := filepath.Join(home, ".kube", "config")
		log.Printf("Using local kube config path: %s\n", configPath)
		kubeConfig, err = clientcmd.BuildConfigFromFlags("", configPath)
		if err != nil {
			panic(err.Error())
		}
	}
	conf.Kube.Clientset, err = kubernetes.NewForConfig(kubeConfig)
	if err != nil {
		panic(err.Error())
	}

	// Establishing connection with PostgreSQL database
	dsn := fmt.Sprintf("host=%s user=%s password=%s dbname=%s port=%v sslmode=%s",
		conf.DB.Host,
		conf.DB.User,
		conf.DB.Password,
		conf.DB.Name,
		conf.DB.Port,
		conf.DB.SSL,
	)

	connected := false
	for !connected {
		db, err = gorm.Open(postgres.New(postgres.Config{
			DSN:                  dsn,
			PreferSimpleProtocol: true, // disables implicit prepared statement usage
		}), &gorm.Config{
			Logger:         logger.Default.LogMode(logger.Silent),
			TranslateError: true,
		})
		if err != nil {
			log.Println("Error while connecting to Postgres")
			log.Println(err)
			log.Println("Retrying in 30 seconds..")
			time.Sleep(30 * time.Second)
		} else {
			connected = true
		}
	}
	config.InitDB(db, conf.RootPassword)

}

func init() {
	// Services
	als = services.NewAuditService(db, conf)
	us = services.NewUserService(db, conf, als)
	ats = services.NewApiTokenService(db, conf, als)
	gs = services.NewGroupService(db, us, conf, als)
	rls = services.NewRoleService(db, conf, gs, als)
	as = services.NewAuthService(conf, us, rls, db, als)
	rs = services.NewRunnerService(db, conf, als)
	js = services.NewJobService(db, conf)
	ts = services.NewTaskService(db, conf, js, rs, als)
	ws = services.NewWebhookService(db, conf, als, ts)
	ss = services.NewSchedulerService(db, conf, als, as, ts)
	if conf.MCP.Enabled {
		ms = services.NewMcpService(ts, js, as, conf.MCP)
	}

	// Controllers
	uc = controllers.NewUserController(us, gs, as, authProviders)
	wc = controllers.NewWebhookController(ws, ts, as, authProviders)
	sc = controllers.NewSchedulerController(ss, as)
	if conf.MCP.Enabled {
		mc = controllers.NewMcpController(ms, as)
	}
	atc = controllers.NewApiTokenController(ats, as, authProviders)
	gc = controllers.NewGroupController(gs, as, authProviders)
	rlc = controllers.NewRoleController(rls, as)
	ac = controllers.NewAuthController(as, authProviders)
	alc = controllers.NewAuditController(als, as)

	rc = controllers.NewRunnerController(rs, as)
	tc = controllers.NewTaskController(ts, as)
	jc = controllers.NewJobController(js, as)
}

//	@title			  Swagger Kriten
//	@version		  v1.1.0
//	@description	  Automation code execution platform.
//  @externalDocs.url https://kriten.io
//	@termsOfService	  http://swagger.io/terms/

//	@contact.name	  Kubecode Support
//	@contact.url	  https://www.kubecode.io/contact
//	@contact.email	  info@kubecode.io

//	@license.name	  Apache 2.0
//	@license.url	  http://www.apache.org/licenses/LICENSE-2.0.html

//	@BasePath	/api/v1

//	@securityDefinitions.apikey	Bearer
//	@in							header
//	@name						Authorization
//	@description				Type "Bearer" followed by a space and JWT token.

func main() {
	// API endpoints definition, fields starting with ':' are not fixed and can contain any string
	// Expected path: /api/v1/runner/:rname/task/:tname
	// Debug mode is default, below switches to ReleaseMode to reduce verbosity
	// gin.SetMode(gin.ReleaseMode)
	router = gin.Default()
	router.Use(cors.New(cors.Config{
		AllowOrigins:     []string{"*"},
		AllowMethods:     []string{"GET", "POST", "PUT", "PATCH", "DELETE"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Content-Range", "Authorization"},
		ExposeHeaders:    []string{"Content-Length", "Content-Range"},
		AllowCredentials: true,
	}))
	router.Use(middlewares.ErrorHandler())
	router.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerfiles.Handler))

	docs.SwaggerInfo.BasePath = "/api/v1"
	basepath := router.Group("/api/v1")
	{
		ac.SetAuthRoutes(basepath)
		audit := basepath.Group("/audit-logs")
		runners := basepath.Group("/runners")
		tasks := basepath.Group("/tasks")
		jobs := basepath.Group("/jobs")
		users := basepath.Group("/users")
		tokens := basepath.Group("/api-tokens")
		groups := basepath.Group("/groups")
		roles := basepath.Group("/roles")
		webhooks := basepath.Group("/webhooks")
		schedulers := basepath.Group("/schedulers")
		{
			alc.SetAuditRoutes(audit, conf)
			rc.SetRunnerRoutes(runners, conf)
			tc.SetTaskRoutes(tasks, conf)
			jc.SetJobRoutes(jobs, conf)
			uc.SetUserRoutes(users, conf)
			atc.SetApiTokenRoutes(tokens, conf)
			wc.SetWebhookRoutes(webhooks, conf)
			sc.SetSchedulerRoutes(schedulers, conf)
			gc.SetGroupRoutes(groups, conf)
			rlc.SetRoleRoutes(roles, conf)
		}
	}

	if conf.MCP.Enabled {
		mc.SetMcpRoutes(basepath.Group("/mcp"), conf)
		log.Println("MCP server enabled at /api/v1/mcp")
	}

	if conf.GRPC.Enabled {
		lis, err := net.Listen("tcp", fmt.Sprintf(":%d", conf.GRPC.Port))
		if err != nil {
			log.Fatal(err)
		}
		grpcServer := grpcserver.NewServer(ts, js, as, conf).GRPCServer()
		go func() {
			log.Fatal(grpcServer.Serve(lis))
		}()
		log.Printf("gRPC server listening on port %d", conf.GRPC.Port)
	}

	js.StartWorkers()
	ss.StartScheduler()

	log.Fatal(router.Run())

}

import { useState, type ComponentType } from 'react'
import {
  BarChart3Icon,
  BoxIcon,
  ChevronRightIcon,
  ChevronsUpDownIcon,
  GalleryHorizontal,
  LayoutDashboardIcon,
  LogOutIcon,
  ReceiptTextIcon,
  Settings,
  ShoppingBagIcon,
  UserRoundIcon,
  UsersIcon,
} from 'lucide-react'
import { Link, useLocation, useNavigate } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarGroup,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarHeader,
  SidebarMenu,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarMenuSub,
  SidebarMenuSubButton,
  SidebarMenuSubItem,
} from './ui/sidebar.tsx'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from './ui/collapsible.tsx'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuGroup,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from './ui/dropdown-menu.tsx'
import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from './ui/alert-dialog.tsx'
import { Avatar, AvatarFallback } from './ui/avatar.tsx'
import { Button } from './ui/button.tsx'
import { useAuth } from '../auth/AuthContext.tsx'
import { logoutRequest, apiClient } from '../lib/api.ts'
import { paginatedChannelsResponseSchema } from '../lib/schemas/channels.ts'
import { settingsMenuGroups } from '../lib/settings-menu.ts'
import { QUESTIONS_ENABLED } from '../lib/features.ts'

interface SidebarItem {
  title: string
  path: string
  icon: ComponentType<{ className?: string }>
  /** Basta uno de estos permisos para ver la entrada (admin siempre la ve). */
  permissions: string[]
}

const productPermissions = [
  'products.view',
  'products_pending.view',
  'products_images.view',
  'products_import.view',
  'products_bulk_update.view',
  'products_channels.view',
]

const settingsPermissions = settingsMenuGroups.flatMap((group) => group.items.map((item) => item.permission))

const sidebarItems: SidebarItem[] = [
  {
    title: 'Dashboard',
    path: '/dashboard',
    icon: LayoutDashboardIcon,
    permissions: ['dashboard.view'],
  },
  {
    title: 'Usuarios',
    path: '/users',
    icon: UsersIcon,
    permissions: ['users.view'],
  },
  {
    title: 'Productos',
    path: '/products',
    icon: BoxIcon,
    permissions: productPermissions,
  },
  {
    title: 'Ventas',
    path: '/sales',
    icon: ReceiptTextIcon,
    permissions: QUESTIONS_ENABLED ? ['sales.view', 'questions.view'] : ['sales.view'],
  },
  {
    title: 'MercadoLibre',
    path: '/meli',
    icon: ShoppingBagIcon,
    permissions: ['meli_listings.view'],
  },
  {
    title: 'Reportes',
    path: '/reports',
    icon: BarChart3Icon,
    permissions: ['reports.view'],
  },
  {
    title: 'Configuración',
    path: '/settings',
    icon: Settings,
    permissions: settingsPermissions,
  },
]

function getInitials(name: string): string {
  const initials = name
    .trim()
    .split(/\s+/)
    .map((part) => part[0] ?? '')
    .slice(0, 2)
    .join('')
    .toUpperCase()

  return initials || '?'
}

export function AppSidebar() {
  const location = useLocation()
  const navigate = useNavigate()
  const { session, logout, can } = useAuth()

  const username = session?.user.username ?? 'Usuario'
  const role = session?.user.role ?? ''

  const [confirmLogoutOpen, setConfirmLogoutOpen] = useState(false)
  const [loggingOut, setLoggingOut] = useState(false)

  const { data: channelsData } = useQuery({
    queryKey: ['sidebar-product-channels'],
    queryFn: async () => {
      const response = await apiClient.get('/api/channels', {
        params: { offset: 0, pageSize: 100 },
      })
      return paginatedChannelsResponseSchema.parse(response.data)
    },
    staleTime: 60_000,
    enabled: can('products_channels.view'),
  })

  const productChannels = (channelsData?.channels ?? []).filter(
    (channel) => channel.status === 'active' && channel.connectionCount > 0,
  )

  async function handleConfirmLogout() {
    setLoggingOut(true)
    try {
      await logoutRequest()
    } catch {
      // El token se limpia localmente pase lo que pase; si el backend falla
      // igual cerramos la sesión en el cliente.
    } finally {
      setLoggingOut(false)
      setConfirmLogoutOpen(false)
      logout()
      navigate('/login', { replace: true })
    }
  }

  return (
    <Sidebar collapsible="icon">
      <SidebarHeader>
        <SidebarMenu>
            <SidebarMenuItem>
                <SidebarMenuButton size="lg">
                    <div className="flex aspect-square size-8 items-center justify-center rounded-lg bg-sidebar-primary text-sidebar-primary-foreground">
                        <GalleryHorizontal className="size-4" />
                    </div>
                    <span>Admin Dashboard</span>
                </SidebarMenuButton>
            </SidebarMenuItem>
        </SidebarMenu>
      </SidebarHeader>

      <SidebarContent>
        <SidebarGroup>
          <SidebarGroupLabel>Navegacion</SidebarGroupLabel>
          <SidebarGroupContent>
            <SidebarMenu>
              {sidebarItems.filter((item) => can(...item.permissions)).map((item) => {
                const Icon = item.icon
                const isActive =
                  location.pathname === item.path ||
                  location.pathname.startsWith(`${item.path}/`)

                if (item.path === '/meli') {
                  return (
                    <Collapsible
                      key={item.path}
                      defaultOpen={isActive}
                      className="group/collapsible"
                      render={<SidebarMenuItem />}
                    >
                      <CollapsibleTrigger
                        render={
                          <SidebarMenuButton isActive={isActive} tooltip={item.title}>
                            <Icon />
                            <span>{item.title}</span>
                            <ChevronRightIcon className="ml-auto transition-transform data-panel-open:rotate-90" />
                          </SidebarMenuButton>
                        }
                      />
                      <CollapsibleContent>
                        <SidebarMenuSub>
                          <SidebarMenuSubItem>
                            <SidebarMenuSubButton
                              render={<Link to="/meli/listings" />}
                              isActive={location.pathname === '/meli/listings'}
                            >
                              <span>Publicaciones</span>
                            </SidebarMenuSubButton>
                          </SidebarMenuSubItem>
                        </SidebarMenuSub>
                      </CollapsibleContent>
                    </Collapsible>
                  )
                }

                if (item.path === '/reports') {
                  return (
                    <Collapsible
                      key={item.path}
                      defaultOpen={isActive}
                      className="group/collapsible"
                      render={<SidebarMenuItem />}
                    >
                      <CollapsibleTrigger
                        render={
                          <SidebarMenuButton isActive={isActive} tooltip={item.title}>
                            <Icon />
                            <span>{item.title}</span>
                            <ChevronRightIcon className="ml-auto transition-transform data-panel-open:rotate-90" />
                          </SidebarMenuButton>
                        }
                      />
                      <CollapsibleContent>
                        <SidebarMenuSub>
                          <SidebarMenuSubItem>
                            <SidebarMenuSubButton
                              render={<Link to="/reports/publications" />}
                              isActive={location.pathname === '/reports/publications'}
                            >
                              <span>Publicaciones</span>
                            </SidebarMenuSubButton>
                          </SidebarMenuSubItem>
                        </SidebarMenuSub>
                      </CollapsibleContent>
                    </Collapsible>
                  )
                }

                // Sin preguntas, Ventas es una entrada simple.
                if (item.path === '/sales' && QUESTIONS_ENABLED) {
                  const isQuestions = location.pathname === '/sales/questions'

                  return (
                    <Collapsible
                      key={item.path}
                      defaultOpen={isActive}
                      className="group/collapsible"
                      render={<SidebarMenuItem />}
                    >
                      <CollapsibleTrigger
                        render={
                          <SidebarMenuButton isActive={isActive} tooltip={item.title}>
                            <Icon />
                            <span>{item.title}</span>
                            <ChevronRightIcon className="ml-auto transition-transform data-panel-open:rotate-90" />
                          </SidebarMenuButton>
                        }
                      />
                      <CollapsibleContent>
                        <SidebarMenuSub>
                          {can('sales.view') ? (
                          <SidebarMenuSubItem>
                            <SidebarMenuSubButton
                              render={<Link to="/sales" />}
                              isActive={isActive && !isQuestions}
                            >
                              <span>Ventas</span>
                            </SidebarMenuSubButton>
                          </SidebarMenuSubItem>
                          ) : null}
                          {can('questions.view') ? (
                          <SidebarMenuSubItem>
                            <SidebarMenuSubButton
                              render={<Link to="/sales/questions" />}
                              isActive={isQuestions}
                            >
                              <span>Preguntas</span>
                            </SidebarMenuSubButton>
                          </SidebarMenuSubItem>
                          ) : null}
                        </SidebarMenuSub>
                      </CollapsibleContent>
                    </Collapsible>
                  )
                }

                if (item.path === '/products') {
                  return (
                    <Collapsible
                      key={item.path}
                      defaultOpen={isActive}
                      className="group/collapsible"
                      render={<SidebarMenuItem />}
                    >
                      <CollapsibleTrigger
                        render={
                          <SidebarMenuButton isActive={isActive} tooltip={item.title}>
                            <Icon />
                            <span>{item.title}</span>
                            <ChevronRightIcon className="ml-auto transition-transform data-panel-open:rotate-90" />
                          </SidebarMenuButton>
                        }
                      />
                      <CollapsibleContent>
                        <SidebarMenuSub>
                          {can('products.view') ? (
                          <SidebarMenuSubItem>
                            <SidebarMenuSubButton
                              render={<Link to="/products" />}
                              isActive={location.pathname === '/products'}
                            >
                              <span>Todos</span>
                            </SidebarMenuSubButton>
                          </SidebarMenuSubItem>
                          ) : null}
                          {can('products_pending.view') ? (
                          <SidebarMenuSubItem>
                            <SidebarMenuSubButton
                              render={<Link to="/products/pending" />}
                              isActive={location.pathname === '/products/pending'}
                            >
                              <span>Pendientes</span>
                            </SidebarMenuSubButton>
                          </SidebarMenuSubItem>
                          ) : null}
                          {can('products_images.view') ? (
                          <SidebarMenuSubItem>
                            <SidebarMenuSubButton
                              render={<Link to="/products/images" />}
                              isActive={location.pathname === '/products/images'}
                            >
                              <span>Imágenes</span>
                            </SidebarMenuSubButton>
                          </SidebarMenuSubItem>
                          ) : null}
                          {can('products_import.view') ? (
                          <SidebarMenuSubItem>
                            <SidebarMenuSubButton
                              render={<Link to="/products/import" />}
                              isActive={location.pathname === '/products/import'}
                            >
                              <span>Importar</span>
                            </SidebarMenuSubButton>
                          </SidebarMenuSubItem>
                          ) : null}
                          {can('products_channels.view') && productChannels.map((channel) => {
                            const channelPath = `/products/channels/${channel.id}`
                            const isChannelActive = location.pathname === channelPath

                            return (
                              <SidebarMenuSubItem key={channel.id}>
                                <SidebarMenuSubButton
                                  render={<Link to={channelPath} />}
                                  isActive={isChannelActive}
                                >
                                  <span>{channel.name}</span>
                                </SidebarMenuSubButton>
                              </SidebarMenuSubItem>
                            )
                          })}
                        </SidebarMenuSub>
                      </CollapsibleContent>
                    </Collapsible>
                  )
                }

                return (
                  <SidebarMenuItem key={item.path}>
                    <SidebarMenuButton
                      render={<Link to={item.path} />}
                      isActive={isActive}
                      tooltip={item.title}
                    >
                      <Icon />
                      <span>{item.title}</span>
                    </SidebarMenuButton>
                  </SidebarMenuItem>
                )
              })}
            </SidebarMenu>
          </SidebarGroupContent>
        </SidebarGroup>
      </SidebarContent>

      <SidebarFooter>
        <SidebarMenu>
          <SidebarMenuItem>
            <DropdownMenu>
              <DropdownMenuTrigger
                render={
                  <SidebarMenuButton
                    size="lg"
                    className="data-popup-open:bg-sidebar-accent data-popup-open:text-sidebar-accent-foreground"
                  >
                    <Avatar>
                      <AvatarFallback className="rounded-lg">
                        {getInitials(username)}
                      </AvatarFallback>
                    </Avatar>
                    <div className="grid flex-1 text-left text-sm leading-tight">
                      <span className="truncate font-medium">{username}</span>
                      {role ? (
                        <span className="truncate text-xs text-muted-foreground">
                          {role}
                        </span>
                      ) : null}
                    </div>
                    <ChevronsUpDownIcon className="ml-auto size-4" />
                  </SidebarMenuButton>
                }
              />
              <DropdownMenuContent
                className="min-w-56"
                side="top"
                align="end"
                sideOffset={8}
              >
                <DropdownMenuGroup>
                  <DropdownMenuLabel className="font-normal">
                    <div className="grid text-left text-sm leading-tight">
                      <span className="truncate font-medium text-foreground">
                        {username}
                      </span>
                      {role ? (
                        <span className="truncate text-xs text-muted-foreground">
                          {role}
                        </span>
                      ) : null}
                    </div>
                  </DropdownMenuLabel>
                </DropdownMenuGroup>
                <DropdownMenuSeparator />
                <DropdownMenuGroup>
                  <DropdownMenuItem onClick={() => navigate('/profile')}>
                    <UserRoundIcon />
                    Mi perfil
                  </DropdownMenuItem>
                </DropdownMenuGroup>
                <DropdownMenuSeparator />
                <DropdownMenuItem
                  variant="destructive"
                  onClick={() => setConfirmLogoutOpen(true)}
                >
                  <LogOutIcon />
                  Cerrar sesion
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>

            <AlertDialog
              open={confirmLogoutOpen}
              onOpenChange={setConfirmLogoutOpen}
            >
              <AlertDialogContent>
                <AlertDialogHeader>
                  <AlertDialogTitle>Cerrar sesión</AlertDialogTitle>
                  <AlertDialogDescription>
                    ¿Seguro que quieres cerrar sesión? Tendrás que volver a
                    iniciar sesión para acceder al panel.
                  </AlertDialogDescription>
                </AlertDialogHeader>
                <AlertDialogFooter>
                  <AlertDialogCancel disabled={loggingOut}>
                    Cancelar
                  </AlertDialogCancel>
                  <Button
                    variant="destructive"
                    onClick={() => void handleConfirmLogout()}
                    disabled={loggingOut}
                  >
                    {loggingOut ? 'Cerrando sesión…' : 'Cerrar sesión'}
                  </Button>
                </AlertDialogFooter>
              </AlertDialogContent>
            </AlertDialog>
          </SidebarMenuItem>
        </SidebarMenu>
      </SidebarFooter>
    </Sidebar>
  )
}
